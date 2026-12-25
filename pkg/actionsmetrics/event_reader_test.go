package actionsmetrics

import (
	"strings"
	"testing"
	"time"
)

const jobStart = "2026-01-01T10:00:00.0000000Z Waiting for a runner to pick up this job...\n" +
	"2026-01-01T10:00:03.0000000Z Job is about to start running on the runner: test\n"

func TestParseWorkflowJobLogs(t *testing.T) {
	for _, tc := range []struct {
		name string
		logs string
		want ParseResult
	}{
		{"empty", "", ParseResult{ExitCode: "null"}},
		{"last ordinary line", jobStart +
			"2026-01-01T10:00:04.0000000Z first\n" +
			"2026-01-01T10:00:08.5000000Z\tlast\r\n" +
			"2026-01-01T10:00:09.0000000Z ##[error]Process completed with exit code 1.\n" +
			"2026-01-01T10:00:10.0000000Z ##[error]Process completed with exit code 2.\n" +
			"2026-01-01T10:00:11.0000000Z \n" + strings.Repeat("ignored\n", 2000),
			ParseResult{ExitCode: "2", QueueTime: 3 * time.Second, RunTime: 5500 * time.Millisecond}},
		{"invalid timestamp shape", jobStart +
			"2026-01-01T10:00:04.0000000Z first\n" +
			"2026-01-01T10:00:09Z ignored\n" +
			"2026-01-01T10:00:12.0000000Zno separator",
			ParseResult{ExitCode: "null", QueueTime: 3 * time.Second, RunTime: time.Second}},
		{"no final newline", jobStart + "2026-01-01T10:00:09.0000000Z done",
			ParseResult{ExitCode: "null", QueueTime: 3 * time.Second, RunTime: 6 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseWorkflowJobLogs(strings.NewReader(tc.logs)); *got != tc.want {
				t.Fatalf("got %+v, want %+v", *got, tc.want)
			}
		})
	}
}

func BenchmarkWorkflowJobLogs(b *testing.B) {
	for _, tc := range []struct {
		name         string
		lines, width int
	}{
		{"short", 10, 80},
		{"build", 10000, 80},
		{"verbose", 100000, 80},
		{"wide", 1000, 4096},
	} {
		b.Run(tc.name, func(b *testing.B) {
			line := "2026-01-01T10:00:04.0000000Z " + strings.Repeat("x", tc.width) + "\n"
			logs := jobStart + strings.Repeat(line, tc.lines) +
				"2026-01-01T10:01:03.0000000Z done\n" +
				"2026-01-01T10:01:04.0000000Z ##[error]Process completed with exit code 1.\n"
			want := ParseResult{ExitCode: "1", QueueTime: 3 * time.Second, RunTime: time.Minute}
			b.SetBytes(int64(len(logs)))
			b.ReportAllocs()
			for b.Loop() {
				if got := parseWorkflowJobLogs(strings.NewReader(logs)); *got != want {
					b.Fatalf("got %+v, want %+v", *got, want)
				}
			}
		})
	}
}
