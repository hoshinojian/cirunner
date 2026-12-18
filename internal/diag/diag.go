// Package diag 采集诊断材料（REDESIGN §5.4）：health 全量 + 各段文本。
// 单段失败不影响其他段（该段写 {"error": "..."}）；总输出 ≤1MB。
package diag

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"unicode/utf8"

	"github.com/hoshinojian/cirunner/internal/health"
	"github.com/hoshinojian/cirunner/internal/sys"
)

// Section 是一段文本材料；失败时 Err 非空。
type Section struct {
	Text string `json:"text,omitempty"`
	Err  string `json:"error,omitempty"`
}

// Report 是 diag 的输出。
type Report struct {
	Health   health.Report      `json:"health"`
	Sections map[string]Section `json:"sections"`
}

// maxTotalBytes 是总输出上限（§5.4：≤1MB）。
const maxTotalBytes = 1 << 20

// Collect 采集全部材料。lines 是每段行数（--lines）。
func Collect(ctx context.Context, h *sys.Host, lines int) Report {
	r := Report{Sections: map[string]Section{}}
	r.Health = health.Collect(ctx, h)

	collect := func(key string, f func() (string, error)) {
		txt, err := f()
		if err != nil {
			r.Sections[key] = Section{Err: err.Error()}
			return
		}
		r.Sections[key] = Section{Text: txt}
	}

	collect("cloud-init-output.log", func() (string, error) {
		return h.ReadFileTail(ctx, "/var/log/cloud-init-output.log", lines)
	})
	collect("runner-journal", func() (string, error) {
		return h.JournalTail(ctx, "actions.runner.*", lines)
	})
	// P139 Listener 挂起的关键证据在 _diag 日志
	collect("runner-diag-log", func() (string, error) {
		return h.LatestDiagLog(ctx, "Runner_*.log", lines)
	})
	collect("runner-worker-log", func() (string, error) {
		return h.LatestDiagLog(ctx, "Worker_*.log", lines)
	})
	collect("docker-journal", func() (string, error) {
		return h.JournalTail(ctx, "docker", lines)
	})
	collect("docker-ps", func() (string, error) {
		return h.DockerPS(ctx)
	})
	collect("df-h", func() (string, error) {
		out, err := h.Cmd.Run(ctx, "df", "-h")
		if err != nil {
			return "", err
		}
		return string(out), nil
	})
	collect("free-m", func() (string, error) {
		out, err := h.Cmd.Run(ctx, "free", "-m")
		if err != nil {
			return "", err
		}
		return string(out), nil
	})
	collect("dmesg-tail", func() (string, error) {
		return h.DmesgTail(ctx, lines)
	})
	// unattended-upgrades 坑的证据
	collect("apt-20auto-upgrades", func() (string, error) {
		return h.AptAutoUpgrades(ctx)
	})
	collect("apt-history", func() (string, error) {
		return h.AptHistoryTail(ctx, lines)
	})

	r.limitOutput()
	return r
}

// limitOutput 只序列化一次报告框架。每个非空字段放一个单字节占位符，
// 其余预算按 JSON 转义后的字节数分给各段，先保全短段，长段平分余额。
func (r *Report) limitOutput() {
	type field struct {
		key   string
		isErr bool
		size  int
	}
	frame := Report{Health: r.Health, Sections: make(map[string]Section, len(r.Sections))}
	fields := make([]field, 0, len(r.Sections))
	for key, s := range r.Sections {
		var stub Section
		if s.Text != "" {
			stub.Text = "x"
			fields = append(fields, field{key, false, jsonSize(s.Text)})
		}
		if s.Err != "" {
			stub.Err = "x"
			fields = append(fields, field{key, true, jsonSize(s.Err)})
		}
		frame.Sections[key] = stub
	}
	b, err := json.MarshalIndent(frame, "", "  ")
	remaining := maxTotalBytes - 1 - len(b) + len(fields) // CLI 行尾换行
	if err != nil || remaining < len(fields) {
		*r = Report{Sections: map[string]Section{"diag": {Err: "健康检查输出过大，无法在 1 MiB 内返回"}}}
		return
	}
	slices.SortStableFunc(fields, func(a, b field) int {
		if a.size == b.size {
			return cmp.Compare(a.key, b.key)
		}
		return cmp.Compare(a.size, b.size)
	})
	for i, f := range fields {
		share := remaining / (len(fields) - i)
		remaining -= min(f.size, share)
		if f.size <= share {
			continue
		}
		s := r.Sections[f.key]
		if f.isErr {
			s.Err = abbreviate(s.Err, share)
		} else {
			s.Text = abbreviate(s.Text, share)
		}
		r.Sections[f.key] = s
	}
}

// jsonRuneBytes 对齐 encoding/json 默认 HTML 转义，不含外侧引号。
// 非法 UTF-8 通过宽度 1 区别于合法的 U+FFFD。
func jsonRuneBytes(r rune, width int) int {
	switch r {
	case '"', '\\', '\n', '\r', '\t', '\b', '\f':
		return 2
	case '<', '>', '&', '\u2028', '\u2029':
		return 6
	}
	if r < 0x20 || r == utf8.RuneError && width == 1 {
		return 6
	}
	return width
}

// 超出报告上限后只需判定它放不下。
func jsonSize(s string) int {
	if len(s) > maxTotalBytes {
		return maxTotalBytes + 1
	}
	n := 0
	for len(s) > 0 && n <= maxTotalBytes {
		r, w := utf8.DecodeRuneInString(s)
		n += jsonRuneBytes(r, w)
		s = s[w:]
	}
	return n
}

const marker = "\n...[diag 截断]...\n"

// 调用方已确认超限。按完整字符从两端取样，中间不再扫描。
func abbreviate(s string, limit int) string {
	left := limit - jsonSize(marker)
	if left < 0 {
		return ""
	}
	reserveTail := left / 2
	head, tail := 0, len(s)
	for head < tail {
		r, w := utf8.DecodeRuneInString(s[head:tail])
		cost := jsonRuneBytes(r, w)
		if left-cost < reserveTail {
			break
		}
		head += w
		left -= cost
	}
	for head < tail {
		r, w := utf8.DecodeLastRuneInString(s[head:tail])
		cost := jsonRuneBytes(r, w)
		if left < cost {
			break
		}
		tail -= w
		left -= cost
	}
	return s[:head] + marker + s[tail:]
}
