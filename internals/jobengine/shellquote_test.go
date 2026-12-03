package jobengine

import "testing"

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"php artisan queue:work":       `'php artisan queue:work'`,
		"echo 'hi'":                    `'echo '\''hi'\'''`,
		`echo "hi"`:                    `'echo "hi"'`,
		"while true; do echo hi; done": `'while true; do echo hi; done'`,
		"a && b || c | grep x":         `'a && b || c | grep x'`,
		"PORT=$PORT node worker.js":    `'PORT=$PORT node worker.js'`,
	}
	for command, want := range cases {
		if got := shellQuote(command); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", command, got, want)
		}
	}
}
