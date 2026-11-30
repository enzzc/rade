package main

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/enzzc/rade/internal/storage"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestS3ConfigFromEnv(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(keyFile, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := map[string]string{
		"RADE_S3_ENDPOINT":        "https://s3.example.com",
		"RADE_S3_BUCKET":          "images",
		"RADE_S3_ACCESS_KEY":      "AK",
		"RADE_S3_SECRET_KEY_FILE": keyFile,
	}
	cfg, err := s3ConfigFromEnv(env(base))
	if err != nil {
		t.Fatal(err)
	}
	want := storage.S3Config{
		Endpoint: "https://s3.example.com", Region: "us-east-1", Bucket: "images",
		AccessKey: "AK", SecretKey: "s3cret", PathStyle: true,
	}
	if cfg != want {
		t.Errorf("config = %+v, want %+v", cfg, want)
	}

	for _, tc := range []struct {
		name    string
		set     map[string]string
		wantErr string
	}{
		{"virtual host", map[string]string{"RADE_S3_PATH_STYLE": "false"}, ""},
		{"bad path style", map[string]string{"RADE_S3_PATH_STYLE": "maybe"}, "RADE_S3_PATH_STYLE"},
		{"both key sources", map[string]string{"RADE_S3_SECRET_KEY": "x"}, "both"},
		{"missing", map[string]string{"RADE_S3_BUCKET": "", "RADE_S3_ACCESS_KEY": ""}, "missing RADE_S3_BUCKET, RADE_S3_ACCESS_KEY"},
		{"unreadable file", map[string]string{"RADE_S3_SECRET_KEY_FILE": "/nonexistent"}, "RADE_S3_SECRET_KEY_FILE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := map[string]string{}
			maps.Copy(m, base)
			maps.Copy(m, tc.set)
			cfg, err := s3ConfigFromEnv(env(m))
			if tc.wantErr == "" {
				if err != nil || cfg.PathStyle {
					t.Errorf("config = %+v, %v; want virtual-host addressing", cfg, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %v, want one mentioning %q", err, tc.wantErr)
			}
		})
	}
}

func TestRun(t *testing.T) {
	var out bytes.Buffer
	if err := run(t.Context(), []string{"version"}, env(nil), &out); err != nil || out.String() != "dev\n" {
		t.Errorf("version: %q, %v", out.String(), err)
	}
	if err := run(t.Context(), []string{"nope"}, env(nil), &out); err == nil {
		t.Error("unknown command succeeded")
	}
	if err := run(t.Context(), []string{"probe"}, env(nil), &out); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("probe without config: %v", err)
	}
}

func TestDescribeRule(t *testing.T) {
	got := describeRule(storage.UploadsRule)
	want := `rade-uploads: prefix "uploads/", expire after 1 day(s), abort uploads after 1 day(s)`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
