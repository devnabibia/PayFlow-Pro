package main

import (
	"errors"
	"strings"
	"testing"
)

func TestBanner_ShellSpecific(t *testing.T) {
	win := banner("windows", ":8080", "tok", true)
	for _, want := range []string{"Invoke-RestMethod", "demo.ps1", "http://localhost:8080"} {
		if !strings.Contains(win, want) {
			t.Errorf("windows banner missing %q:\n%s", want, win)
		}
	}
	if strings.Contains(win, "curl ") {
		t.Errorf("windows banner must not suggest curl (PowerShell aliases it to Invoke-WebRequest):\n%s", win)
	}
	nix := banner("linux", "0.0.0.0:9000", "tok", false)
	if !strings.Contains(nix, "curl -X POST http://localhost:9000/admin/merchants") || !strings.Contains(nix, "demo.sh") {
		t.Errorf("unix banner wrong:\n%s", nix)
	}
}

func TestPortInUseHelp(t *testing.T) {
	err := portInUseHelp("windows", ":8080", errors.New("bind: in use"))
	for _, want := range []string{`$env:HTTP_ADDR`, "Get-NetTCPConnection -LocalPort 8080", "docker compose down", "bind: in use"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("windows help missing %q:\n%v", want, err)
		}
	}
	if !strings.Contains(portInUseHelp("linux", ":8080", errors.New("x")).Error(), "HTTP_ADDR=:8081 go run .") {
		t.Error("unix help missing the env-var form")
	}
}
