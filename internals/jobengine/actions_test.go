package jobengine

import (
	"context"
	"testing"
)

func TestActionRegistryCoversEveryAction(t *testing.T) {
	want := []string{
		"site_create",
		"site_delete",
		"site_sync",
		"command",
		"install_nginx",
		"install_node",
		"install_bun",
		"deploy",
		"read_env",
		"write_env",
		"update_env",
		"site_raw_nginx",
		"read_nginx_config",
		"ssl_issue",
		"ssh_key_sync",
		"ssh_key_add",
		"ssh_key_remove",
		"system_dns_repair",
		"service_restart",
		"daemon_install_supervisor",
		"daemon_create",
		"daemon_delete",
		"daemon_restart",
		"diagnostics",
		"self_update",
		"sshnitch_configure",
		"sshnitch_test",
		"sshnitch_update",
		"sshnitch_status",
	}

	if len(actionRegistry) != len(want) {
		t.Fatalf("action registry has %d actions, want %d", len(actionRegistry), len(want))
	}
	for _, name := range want {
		spec, ok := actionRegistry[name]
		if !ok {
			t.Errorf("action %q is not registered", name)
			continue
		}
		if spec.Run == nil {
			t.Errorf("action %q has no handler", name)
		}
	}
}

func TestActionRegistryScopesAndTimeoutProfiles(t *testing.T) {
	siteScoped := []string{
		"site_create", "site_delete", "site_sync", "command", "deploy",
		"read_env", "write_env", "update_env", "site_raw_nginx",
		"read_nginx_config", "daemon_create", "daemon_delete", "daemon_restart",
	}
	for _, name := range siteScoped {
		if !actionRegistry[name].SiteScoped {
			t.Errorf("action %q should require a site name", name)
		}
	}
	daemonScoped := []string{"daemon_create", "daemon_delete", "daemon_restart"}
	for _, name := range daemonScoped {
		if !actionRegistry[name].DaemonScoped {
			t.Errorf("action %q should require a daemon name", name)
		}
	}
	if timeoutProfileFor("deploy") != timeoutDeploy {
		t.Fatal("deploy must use the deploy timeout profile")
	}
	for _, name := range []string{"command", "diagnostics", "unknown-test-action"} {
		if timeoutProfileFor(name) != timeoutDefault {
			t.Errorf("action %q should use the default timeout profile", name)
		}
	}
}

func TestActionContextCompleteIsIdempotent(t *testing.T) {
	client := &fakeJobClient{}
	ac := &ActionContext{
		Ctx:       context.Background(),
		NotifyCtx: context.Background(),
		JobID:     9,
		Action:    "sshnitch_status",
		Client:    client,
	}
	if err := ac.Complete("success", "", map[string]string{"ok": "yes"}); err != nil {
		t.Fatalf("first Complete: %v", err)
	}
	if err := ac.Complete("failed", "duplicate", nil); err != nil {
		t.Fatalf("second Complete: %v", err)
	}
	completions := client.allCompletions()
	if len(completions) != 1 {
		t.Fatalf("completions = %+v, want exactly one", completions)
	}
	if completions[0].status != "success" {
		t.Fatalf("status = %q, want success", completions[0].status)
	}
	if !ac.completed {
		t.Fatal("ActionContext was not marked completed")
	}
}
