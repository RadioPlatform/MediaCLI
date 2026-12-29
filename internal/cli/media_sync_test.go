package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// syncTestServer accepts uploads for one station that has none of the songs asked about.
func syncTestServer(t *testing.T, chunks *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Limit", "60000")
		reply := func(data any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": data}) }
		switch {
		case strings.HasSuffix(r.URL.Path, "/cli/stations"):
			reply([]map[string]string{{"uuid": "station-1", "name": "Accra Radio"}})
		case strings.HasSuffix(r.URL.Path, "/media/existing"):
			reply([]string{})
		case r.Method == http.MethodGet:
			reply(map[string]any{"received_chunks": []int{}})
		default:
			chunks.Add(1)
			if err := r.ParseMultipartForm(6 << 20); err != nil {
				t.Errorf("invalid upload: %v", err)
			}
			if got := r.FormValue("folder"); got != "Music/Afro" {
				t.Errorf("uploaded to folder %q", got)
			}
			size := json.Number(r.FormValue("total_size"))
			parts := strings.Split(r.URL.Path, "/")
			reply(map[string]any{
				"upload_id": parts[len(parts)-2], "chunk_index": 0, "chunks_received": 1, "total_chunks": 1,
				"bytes_received": size, "total_size": size, "complete": true, "track": map[string]string{"uuid": "track-1"},
			})
		}
	}))
	t.Cleanup(srv.Close)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("RADIO_PLATFORM_CLI_KEY", "test-key")
	t.Setenv("RADIO_PLATFORM_CLI_URL", srv.URL)
	return srv
}

func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	stdout := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	defer func() { os.Stdout = stdout }()

	cmd := NewRootCmd()
	cmd.SetArgs(args)
	runErr := cmd.ExecuteContext(context.Background())
	writer.Close()
	printed, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(printed), runErr
}

func TestMediaSyncUploadsOnlyWhenNotADryRun(t *testing.T) {
	var chunks atomic.Int32
	syncTestServer(t, &chunks)
	folder := filepath.Join(t.TempDir(), "Music")
	if err := os.MkdirAll(filepath.Join(folder, "Afro"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "Afro", "song.mp3"), []byte("song"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		args   []string
		chunks int32
		sent   float64
	}{
		{args: []string{"--dry-run"}, chunks: 0, sent: 0},
		{args: []string{"--yes"}, chunks: 1, sent: 1},
	} {
		args := append([]string{"media", "sync", folder, "--station", "Accra Radio", "--json"}, test.args...)
		printed, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("%v failed: %v\n%s", test.args, err, printed)
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(printed), &result); err != nil {
			t.Fatalf("%v: invalid JSON: %v\n%s", test.args, err, printed)
		}
		if result["to_upload"] != float64(1) || result["succeeded"] != test.sent || len(result["results"].([]any)) != 1 {
			t.Errorf("%v: unexpected result: %s", test.args, printed)
		}
		if chunks.Load() != test.chunks {
			t.Errorf("%v: %d chunks sent, want %d", test.args, chunks.Load(), test.chunks)
		}
	}
}

func TestUnknownStationIsReported(t *testing.T) {
	var chunks atomic.Int32
	syncTestServer(t, &chunks)

	printed, err := runCLI(t, "media", "sync", t.TempDir(), "--station", "Nobody FM", "--json")
	if err == nil || !strings.Contains(printed, "Nobody FM") {
		t.Fatalf("expected the station to be named, got %q (%v)", printed, err)
	}
}
