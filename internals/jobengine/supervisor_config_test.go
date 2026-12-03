package jobengine

import (
	"strings"
	"testing"
)

func TestSupervisorProgramConfigHasNoContinuationLines(t *testing.T) {
	conf := supervisorProgramConfig(
		"my-site-worker",
		"sleep 300",
		"/opt/ekilie/sites/my-site/current",
		2,
		"/opt/ekilie/sites/my-site/logs",
		"worker",
		"environment=PORT=\"3000\"\n",
	)

	lines := strings.Split(strings.TrimSuffix(conf, "\n"), "\n")
	for i, line := range lines {
		if i == 0 {
			if !strings.HasPrefix(line, "[program:my-site-worker]") {
				t.Fatalf("first line = %q, want the program header", line)
			}
			continue
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			t.Fatalf("line %d starts with whitespace; supervisor would treat it as a continuation of the previous value: %q", i, line)
		}
	}

	for _, want := range []string{
		"command=/bin/bash -lc 'sleep 300'\n",
		"directory=/opt/ekilie/sites/my-site/current\n",
		"user=ekilie\n",
		"numprocs=2\n",
		"stdout_logfile=/opt/ekilie/sites/my-site/logs/worker.log\n",
		"stderr_logfile=/opt/ekilie/sites/my-site/logs/worker-error.log\n",
		"environment=PORT=\"3000\"\n",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("config missing %q\n%s", want, conf)
		}
	}
}

func TestSupervisorProgramConfigOmitsEmptyEnvironment(t *testing.T) {
	conf := supervisorProgramConfig(
		"my-site-worker",
		"php artisan queue:work",
		"/opt/ekilie/sites/my-site/current",
		1,
		"/opt/ekilie/sites/my-site/logs",
		"worker",
		"",
	)
	if strings.Contains(conf, "environment=") {
		t.Fatalf("empty environment must not be written:\n%s", conf)
	}
	// The command must be exactly one line, without the following key glued on.
	if !strings.Contains(conf, "command=/bin/bash -lc 'php artisan queue:work'\n") {
		t.Fatalf("command line is malformed:\n%s", conf)
	}
}

func TestSupervisorProgramConfigSupportsShellSyntax(t *testing.T) {
	conf := supervisorProgramConfig(
		"my-site-worker",
		"while true; do echo worker; sleep 30; done",
		"/opt/ekilie/sites/my-site/current",
		1,
		"/opt/ekilie/sites/my-site/logs",
		"worker",
		"",
	)
	want := "command=/bin/bash -lc 'while true; do echo worker; sleep 30; done'\n"
	if !strings.Contains(conf, want) {
		t.Fatalf("shell command was not wrapped for bash:\n%s", conf)
	}
}
