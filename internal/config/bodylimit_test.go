package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBodySizeDefaults(t *testing.T) {
	c := defaults()
	if got := c.MaxRequestBodySizeBytes(); got != 1<<20 {
		t.Errorf("MaxRequestBodySizeBytes = %d, want 1 MiB", got)
	}
	// 100 MiB file -> base64 is 4/3 of it, plus 1/16 for escaped slashes and
	// 1 MiB for the JSON around it.
	if got, want := c.MediaMaxRequestBodyBytes(), int64(139810136+8738133+1<<20); got != want {
		t.Errorf("MediaMaxRequestBodyBytes = %d, want %d", got, want)
	}
}

func TestBodySizeEnv(t *testing.T) {
	t.Setenv("WSAPI_MAX_REQUEST_BODY_SIZE", "2MB")
	t.Setenv("WSAPI_MEDIA_MAX_FILE_SIZE", "16MB")
	c := defaults()
	applyEnv(c)
	if got := c.MaxRequestBodySizeBytes(); got != 2<<20 {
		t.Errorf("MaxRequestBodySizeBytes = %d, want 2 MiB", got)
	}
	if got, want := c.MediaMaxRequestBodyBytes(), int64(22369624+1398101+1<<20); got != want {
		t.Errorf("MediaMaxRequestBodyBytes = %d, want %d", got, want)
	}
}

func TestMediaBodyLimitUnlimited(t *testing.T) {
	if got := mediaBodyLimit(0); got != 0 {
		t.Errorf("mediaBodyLimit(0) = %d, want 0 (no limit)", got)
	}
	c := &Config{MaxRequestBodySize: "0"}
	if got := c.MaxRequestBodySizeBytes(); got != 0 {
		t.Errorf(`MaxRequestBodySize "0" = %d, want 0 (no limit)`, got)
	}
}

// An unquoted 0 in YAML turns the caps off, like "0" does.
func TestBodySizeYAMLZero(t *testing.T) {
	t.Setenv("WSAPI_MAX_REQUEST_BODY_SIZE", "")
	t.Setenv("WSAPI_MEDIA_MAX_FILE_SIZE", "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("maxRequestBodySize: 0\nmediaMaxFileSize: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := c.MaxRequestBodySizeBytes(), c.MediaMaxRequestBodyBytes(); a != 0 || b != 0 {
		t.Errorf("caps = %d, %d; want 0, 0 (no limit)", a, b)
	}
}
