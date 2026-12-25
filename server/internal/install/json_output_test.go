package install

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"bedrud/internal/clioutput"
)

// captureInstallStdout redirects both os.Stdout and the clioutput writers to a
// pipe for the duration of fn and returns everything written to stdout.
func captureInstallStdout(t *testing.T, jsonMode bool, fn func()) string {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStdout := os.Stdout
	os.Stdout = w
	clioutput.SetWriters(w, os.Stderr)
	clioutput.SetJSON(jsonMode)
	t.Cleanup(func() {
		clioutput.ResetWriters()
		clioutput.SetJSON(false)
	})

	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()

	fn()

	_ = w.Close()
	<-done
	_ = r.Close()
	os.Stdout = origStdout
	clioutput.ResetWriters()
	clioutput.SetJSON(false)

	return buf.String()
}

// Install/update progress must not leak onto stdout when --json is active,
// otherwise the JSON envelope written by the command layer is not parseable.
func TestInstallProgressHonorsJSONMode(t *testing.T) {
	got := captureInstallStdout(t, true, func() {
		if err := runVersionMigrations("v1.0.0", "dev"); err != nil {
			t.Errorf("runVersionMigrations: %v", err)
		}
	})
	if got != "" {
		t.Fatalf("stdout not empty in --json mode: %q", got)
	}

	got = captureInstallStdout(t, false, func() {
		if err := runVersionMigrations("v1.0.0", "dev"); err != nil {
			t.Errorf("runVersionMigrations: %v", err)
		}
	})
	if !strings.Contains(got, "Skipping versioned install migrations") {
		t.Fatalf("expected progress output without --json, got %q", got)
	}
}
