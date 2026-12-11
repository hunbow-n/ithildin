package main

import (
	"testing"

	"github.com/hunbow-n/ithildin/internal/vault"
)

func TestCheckLaunchdHome(t *testing.T) {
	t.Setenv("ITHIL_HOME", "")
	if err := checkLaunchdHome(); err != nil {
		t.Fatalf("default home: %v", err)
	}
	t.Setenv("ITHIL_HOME", vault.DefaultDir()+"/")
	if err := checkLaunchdHome(); err != nil {
		t.Fatalf("default home set explicitly: %v", err)
	}
	t.Setenv("ITHIL_HOME", t.TempDir())
	if err := checkLaunchdHome(); err == nil {
		t.Fatal("separate home must not touch launchd")
	}
}
