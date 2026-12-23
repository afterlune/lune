package core

import (
	projectconfig "github.com/afterlune/lune/app/internal/host/internal/config"
	"testing"
)

func TestHostUsesProjectConfigurationDirectly(t *testing.T) {
	cfg := projectconfig.DefaultProjectConfig()
	host := Config{ProjectConfig: &cfg}
	if host.ProjectConfig != &cfg {
		t.Fatal("host replaced project configuration")
	}
}

func TestPublicSessionHidesDelegation(t *testing.T) {
	saved := Session{Delegation: &delegation{ParentSessionID: "parent"}}
	if publicSession(saved).Delegation != nil || saved.Delegation == nil {
		t.Fatal("delegation belongs only to the stored session")
	}
}
