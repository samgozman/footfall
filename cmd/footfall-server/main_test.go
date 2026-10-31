package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/samgozman/footfall/internal/store"
)

func TestValidateApp(t *testing.T) {
	ok := store.App{ID: "recurred-dev", TeamID: "ABCDE12345", AttestEnvs: []string{"production", "development"}}
	if err := validateApp(ok); err != nil {
		t.Fatalf("valid app: %v", err)
	}
	bad := store.App{ID: "Recurred", TeamID: "abc", AttestEnvs: []string{"staging"}}
	err := validateApp(bad)
	if err == nil {
		t.Fatal("invalid app accepted")
	}
	for _, want := range []string{"--id", "--team", "--env"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

func TestCommandsNeedDatabaseURL(t *testing.T) {
	for _, args := range [][]string{{"migrate"}, {"app", "list"}, {"partitions"}, {"jobs", "daily"}} {
		cmd := rootCmd(func(string) string { return "" }, &bytes.Buffer{})
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(context.Background())
		if err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
			t.Errorf("%v: %v", args, err)
		}
	}
	cmd := rootCmd(func(string) string { return "" }, &bytes.Buffer{})
	cmd.SetArgs([]string{"jobs", "weekly"})
	if err := cmd.ExecuteContext(context.Background()); err == nil {
		t.Error("unknown job accepted")
	}
}
