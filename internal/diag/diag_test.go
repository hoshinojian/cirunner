package diag

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hoshinojian/cirunner/internal/sys"
)

// fakeDiag：healthy 输出全链；指定的 section 前缀返回空+err 模拟读取失败。
type fakeDiag struct {
	failPrefix string
}

func (f *fakeDiag) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	key := name + " " + strings.Join(args, " ")
	switch {
	case strings.HasPrefix(key, "cloud-init status"):
		return []byte("status: done"), nil
	case strings.HasPrefix(key, "cat /var/lib/cirunner/stage"):
		return []byte("runner-started"), nil
	case strings.HasPrefix(key, "systemctl list-units actions.runner.*"):
		return []byte("actions.runner.demo-repo.mc-1.service loaded active running Runner\n"), nil
	case strings.HasPrefix(key, "systemctl show actions.runner"):
		return []byte("active"), nil
	case strings.HasPrefix(key, "systemctl show docker"):
		return []byte("active"), nil
	case strings.HasPrefix(key, "pgrep -f Runner.Listener"):
		return []byte("42\n"), nil
	case key == "df -h":
		return []byte("disk report"), nil
	case strings.HasPrefix(key, "df -P /"):
		return []byte("Filesystem blocks Used Available Capacity Mounted\nF 100 40 55 45% /\n"), nil
	case strings.HasPrefix(key, "free -m"), strings.HasPrefix(key, "cut -d"):
		return []byte("0 "), nil
	case strings.HasPrefix(key, "cut -d . -f1 /proc/uptime"):
		return []byte("900 "), nil
	case strings.HasPrefix(key, "tail -n "):
		if f.failPrefix != "" && strings.Contains(key, f.failPrefix) {
			return nil, context.DeadlineExceeded
		}
		return []byte("some log line\n"), nil
	}
	return []byte{}, nil
}

// §8.1：diag 单段失败不影响其他段（该段写 {"error"}）。
func TestSectionFailureIsolated(t *testing.T) {
	h := &sys.Host{Cmd: &fakeDiag{failPrefix: "cloud-init-output.log"}}
	r := Collect(context.Background(), h, 10)
	if !r.Health.OK {
		t.Fatalf("health 部分应正常: %+v", r.Health)
	}
	s, ok := r.Sections["cloud-init-output.log"]
	if !ok || s.Err == "" {
		t.Fatalf("失败段应有 error: %+v", r.Sections["cloud-init-output.log"])
	}
	if df := r.Sections["df-h"]; df.Err != "" || df.Text != "disk report" {
		t.Fatalf("某段超时后仍应采集 df: %+v", df)
	}
	if _, ok := r.Sections["free-m"]; !ok {
		t.Fatal("其他段应照常采集")
	}
}

// 各段键齐全。
func TestAllSectionsPresent(t *testing.T) {
	r := Collect(context.Background(), &sys.Host{Cmd: &fakeDiag{}}, 10)
	want := []string{
		"cloud-init-output.log", "runner-journal", "runner-diag-log", "runner-worker-log",
		"docker-journal", "docker-ps", "df-h", "free-m", "dmesg-tail",
		"apt-20auto-upgrades", "apt-history",
	}
	for _, k := range want {
		if _, ok := r.Sections[k]; !ok {
			t.Errorf("缺段 %s", k)
		}
	}
}

type verboseLogs struct{ fakeDiag }

func (f *verboseLogs) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "tail" || name == "journalctl" {
		return []byte("BEGIN" + strings.Repeat("中<&\n", 60000) + "END"), nil
	}
	return f.fakeDiag.Run(ctx, name, args...)
}

func TestDiagEncodedLimit(t *testing.T) {
	r := Collect(t.Context(), &sys.Host{Cmd: &verboseLogs{}}, 200)
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil || len(b)+1 > maxTotalBytes {
		t.Errorf("JSON 连同换行应在上限内: bytes=%d, err=%v", len(b)+1, err)
	}
	for key, s := range r.Sections {
		if !utf8.ValidString(s.Text) {
			t.Errorf("%s 截断破坏 UTF-8", key)
		}
	}
	if s := r.Sections["runner-journal"].Text; !strings.HasPrefix(s, "BEGIN") || !strings.HasSuffix(s, "END") {
		t.Fatal("截断时要保留首尾")
	}
}

func TestDiagBudgetKeepsSmallSections(t *testing.T) {
	small := strings.Repeat("x", 100*1024)
	long := strings.Repeat("<&>", 400000)
	r := Report{Sections: map[string]Section{"df": {Text: small}, "log": {Text: "BEGIN" + long + "END"}, "error": {Err: "reading failed"}}}
	r.limitOutput()
	if r.Sections["df"].Text != small || r.Sections["error"].Err != "reading failed" {
		t.Error("单个超长日志不应挤掉能完整保留的短段")
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil || len(b)+1 > maxTotalBytes || len(b) < maxTotalBytes*9/10 {
		t.Fatalf("应充分使用额度，编码长度 %d: %v", len(b), err)
	}
}

func BenchmarkDiagLimit(b *testing.B) {
	for name, raw := range map[string]string{
		"typical": strings.Repeat("runner ready\n", 200),
		"escaped": strings.Repeat("中<&\n", 60000),
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				r := Report{Sections: map[string]Section{"journal": {Text: raw}, "cloud": {Text: raw}, "worker": {Text: raw}, "docker": {Text: raw}, "dmesg": {Text: raw}, "apt": {Text: raw}}}
				r.limitOutput()
			}
		})
	}
}

func TestJSONSizeMatchesStandardEncoder(t *testing.T) {
	samples := []string{"中文😄\u2028\u2029\ufffd", "\xff\xc3\x80\xc3", "a\r\n<&>\t\"\\"}
	for i := range 256 {
		samples = append(samples, string([]byte{byte(i)}))
	}
	for _, s := range samples {
		encoded, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if got := jsonSize(s); got != len(encoded)-2 {
			t.Fatalf("%q 计算 %d 字节，实际 %d", s, got, len(encoded)-2)
		}
	}
}

func FuzzDiagSize(f *testing.F) {
	for _, s := range []string{"\x80\xef\xff", "\u2028\u2029中<>&", "\t\r\n\\\"", "a\x00b"} {
		f.Add(s, uint16(28))
	}
	f.Fuzz(func(t *testing.T, s string, limit uint16) {
		if len(s) > maxTotalBytes {
			return
		}
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if got := jsonSize(s); got <= maxTotalBytes && got != len(b)-2 || got > maxTotalBytes && len(b)-2 <= maxTotalBytes {
			t.Fatalf("计算长度 %d，实际 %d", got, len(b)-2)
		}
		if len(b)-2 > int(limit) {
			part := abbreviate(s, int(limit))
			enc, err := json.Marshal(part)
			if err != nil || len(enc)-2 > int(limit) || utf8.ValidString(s) && !utf8.ValidString(part) {
				t.Fatalf("截断长度 %d，上限 %d，err=%v", len(enc)-2, limit, err)
			}
		}
	})
}
