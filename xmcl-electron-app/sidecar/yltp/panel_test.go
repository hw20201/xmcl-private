package main

import "testing"

// 主人实测场景: 面板 25567 且监听也被记成 25567
func TestSanitizeConflictConfig(t *testing.T) {
	cfg := defaultConfig()
	cfg.ListenPort = 25567
	cfg.PanelPort = 25567
	got, note := sanitizeConfig(cfg)
	if got.ListenPort != 25566 {
		t.Fatalf("listen=%d want 25566", got.ListenPort)
	}
	if got.PanelPort != 18080 {
		t.Fatalf("panel=%d want 18080", got.PanelPort)
	}
	if note == "" {
		t.Fatal("expected correction note")
	}
	if err := got.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSanitizeListenInPanelRange(t *testing.T) {
	cfg := defaultConfig()
	cfg.ListenPort = 18085
	got, note := sanitizeConfig(cfg)
	if got.ListenPort != 25566 || note == "" {
		t.Fatalf("got %+v note %q", got, note)
	}
}

func TestSanitizeNormalUnchanged(t *testing.T) {
	cfg := defaultConfig()
	got, note := sanitizeConfig(cfg)
	if got != cfg || note != "" {
		t.Fatalf("got %+v note %q", got, note)
	}
}

func TestValidateRejectsSamePort(t *testing.T) {
	cfg := defaultConfig()
	cfg.ListenPort = cfg.PanelPort
	if cfg.validate() == nil {
		t.Fatal("expected error")
	}
	cfg = defaultConfig()
	cfg.ListenPort = 18100
	if cfg.validate() == nil {
		t.Fatal("expected error for panel range")
	}
}
