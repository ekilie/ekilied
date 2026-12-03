package jobengine

import (
	"strings"
	"testing"
)

func TestValidCertificateDomains(t *testing.T) {
	got := validCertificateDomains([]string{
		"App.Example.com",
		"app.example.com ",
		"site-203-0-113-7.sslip.io",
		"",
		"bad domain",
		"bad/../path",
		"-leading.example.com",
	})
	want := "app.example.com,site-203-0-113-7.sslip.io"
	if strings.Join(got, ",") != want {
		t.Fatalf("validCertificateDomains = %v, want %s", got, want)
	}
}
