package jobengine

import "testing"

func TestParseSupervisorStatusLine(t *testing.T) {
	cases := map[string]string{
		"site-worker RUNNING pid 123, uptime 0:01:02":  "RUNNING",
		"site-worker FATAL can't find command 'while'": "FATAL",
		"site-worker STARTING":                         "STARTING",
		"site-worker BACKOFF Exited too quickly":       "BACKOFF",
		"":                                             "",
		"garbage":                                      "",
	}
	for line, want := range cases {
		if got := parseSupervisorStatusLine(line); got != want {
			t.Errorf("parseSupervisorStatusLine(%q) = %q, want %q", line, got, want)
		}
	}
}
