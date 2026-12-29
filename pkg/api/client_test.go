package api

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func testResponse(status int) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("")),
	}
}

func testServer(handler http.HandlerFunc) (*httptest.Server, *Client) {
	srv := httptest.NewServer(handler)
	client := NewClient("test-key",
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithLimiter(rate.NewLimiter(rate.Inf, 1)),
		WithRetryConfig(RetryConfig{
			MaxRetries:     1,
			InitialBackoff: 1 * time.Millisecond,
			MaxBackoff:     10 * time.Millisecond,
		}),
	)
	return srv, client
}

func TestWithBaseURL(t *testing.T) {
	client := NewClient("test-key", WithBaseURL(" https://radio.example.com/ "))
	if got := client.BaseURL(); got != "https://radio.example.com" {
		t.Fatalf("expected normalized URL, got %q", got)
	}
}

func TestListStations(t *testing.T) {
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("missing or wrong authorization header")
		}
		if r.Header.Get("Accept") != "application/json" {
			t.Error("missing accept header")
		}
		if r.URL.Path != "/api/v1/cli/stations" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}

		json.NewEncoder(w).Encode(StationsResponse{
			Data: []Station{
				{UUID: "uuid-1", Name: "Station One"},
				{UUID: "uuid-2", Name: "Station Two"},
			},
		})
	})
	defer srv.Close()

	stations, err := client.ListStations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(stations) != 2 {
		t.Fatalf("expected 2 stations, got %d", len(stations))
	}
	if stations[0].Name != "Station One" {
		t.Errorf("expected Station One, got %s", stations[0].Name)
	}
}

func TestListStationsDirectArray(t *testing.T) {
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]Station{
			{UUID: "uuid-1", Name: "Station One"},
		})
	})
	defer srv.Close()

	stations, err := client.ListStations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(stations) != 1 {
		t.Fatalf("expected 1 station, got %d", len(stations))
	}
}

func Test401Error(t *testing.T) {
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		json.NewEncoder(w).Encode(map[string]string{"message": "Invalid API key"})
	})
	defer srv.Close()

	_, err := client.ListStations(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	ae := AsAPIError(err)
	if ae == nil {
		t.Fatal("expected APIError")
	}
	if ae.Code != ErrAuthFailed {
		t.Errorf("expected ErrAuthFailed, got %s", ae.Code)
	}
	if ae.HTTPStatus != 401 {
		t.Errorf("expected 401, got %d", ae.HTTPStatus)
	}
}

func Test422ErrorPreservesServerMessage(t *testing.T) {
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "Unsupported audio codec"})
	})
	defer srv.Close()

	_, err := client.ListStations(context.Background())
	ae := AsAPIError(err)
	if ae == nil {
		t.Fatal("expected API error")
	}
	if ae.Message != "Unsupported audio codec" {
		t.Fatalf("expected server message, got %q", ae.Message)
	}
}

func Test403Error(t *testing.T) {
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		json.NewEncoder(w).Encode(map[string]string{"message": "Forbidden"})
	})
	defer srv.Close()

	_, err := client.ListStations(context.Background())
	ae := AsAPIError(err)
	if ae == nil || ae.Code != ErrAuthForbidden {
		t.Errorf("expected ErrAuthForbidden, got %v", ae)
	}
}

func Test404Error(t *testing.T) {
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
	})
	defer srv.Close()

	_, err := client.ListStations(context.Background())
	ae := AsAPIError(err)
	if ae == nil || ae.Code != ErrNotFound {
		t.Errorf("expected ErrNotFound, got %v", ae)
	}
}

func Test429RetryThenSuccess(t *testing.T) {
	attempts := 0
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			return
		}
		json.NewEncoder(w).Encode(StationsResponse{Data: []Station{{UUID: "u1", Name: "S1"}}})
	})
	defer srv.Close()

	client.retryCfg.MaxRetries = 2
	client.retryCfg.InitialBackoff = 1 * time.Millisecond

	stations, err := client.ListStations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(stations) != 1 {
		t.Errorf("expected 1 station, got %d", len(stations))
	}
	if attempts != 2 {
		t.Errorf("expected 2 attempts, got %d", attempts)
	}
}

func Test429RetryExhausted(t *testing.T) {
	attempts := 0
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(429)
	})
	defer srv.Close()

	client.retryCfg.MaxRetries = 2
	client.retryCfg.InitialBackoff = 1 * time.Millisecond

	_, err := client.ListStations(context.Background())
	if err == nil {
		t.Fatal("expected error after retry exhaustion")
	}
	if attempts != 3 { // initial + 2 retries
		t.Errorf("expected 3 attempts, got %d", attempts)
	}
}

func TestListFolders(t *testing.T) {
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		expected := "/api/v1/cli/stations/station-uuid/media/folders"
		if r.URL.Path != expected {
			t.Errorf("expected %s, got %s", expected, r.URL.Path)
		}
		json.NewEncoder(w).Encode(map[string]any{
			"data": []string{"Folder 1", "Folder 2"},
		})
	})
	defer srv.Close()

	folders, err := client.ListFolders(context.Background(), "station-uuid")
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 2 {
		t.Fatalf("expected 2 folders, got %d", len(folders))
	}
	if folders[0].Name != "Folder 1" {
		t.Errorf("expected Folder 1, got %s", folders[0].Name)
	}
}

func TestCreateFolder(t *testing.T) {
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("expected POST, got %s", r.Method)
		}
		body, _ := io.ReadAll(r.Body)
		var req CreateFolderRequest
		json.Unmarshal(body, &req)
		if req.Name != "New Folder" {
			t.Errorf("expected New Folder, got %s", req.Name)
		}
		json.NewEncoder(w).Encode(map[string]any{
			"message": "Folder created.",
			"data":    map[string]string{"folder": "New Folder"},
		})
	})
	defer srv.Close()

	folder, err := client.CreateFolder(context.Background(), "station-uuid", "New Folder")
	if err != nil {
		t.Fatal(err)
	}
	if folder.Name != "New Folder" {
		t.Errorf("expected New Folder, got %s", folder.Name)
	}
}

func TestListMedia(t *testing.T) {
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "1" {
			t.Errorf("expected page=1")
		}
		if r.URL.Query().Get("folder") != "High Rotation" {
			t.Errorf("expected folder query")
		}
		json.NewEncoder(w).Encode(MediaResponse{
			Data: []MediaItem{
				{
					UUID:             "track-1",
					OriginalFilename: "song.mp3",
					Filename:         "song.mp3",
					SizeBytes:        1000,
					DurationSeconds:  120,
					Folder:           "High Rotation",
				},
			},
			Meta: PaginationMeta{
				CurrentPage: 1,
				LastPage:    1,
				PerPage:     50,
				Total:       1,
			},
		})
	})
	defer srv.Close()

	resp, err := client.ListMedia(context.Background(), "station-uuid", MediaListParams{
		Page:    1,
		PerPage: 50,
		Folder:  "High Rotation",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("expected 1 media item, got %d", len(resp.Data))
	}
	if resp.Data[0].DisplayFilename() != "song.mp3" {
		t.Errorf("expected song.mp3, got %s", resp.Data[0].DisplayFilename())
	}
	if resp.Data[0].DisplaySize() != 1000 {
		t.Errorf("expected size 1000, got %d", resp.Data[0].DisplaySize())
	}
	if resp.Meta.CurrentPage != 1 {
		t.Errorf("expected page 1, got %d", resp.Meta.CurrentPage)
	}
}

func TestListMediaDirectArray(t *testing.T) {
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]MediaItem{
			{ID: 1, Filename: "song.mp3", Size: 1000},
		})
	})
	defer srv.Close()

	resp, err := client.ListMedia(context.Background(), "station-uuid", MediaListParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("expected 1 media item, got %d", len(resp.Data))
	}
}

func TestUploadMedia(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "test.mp3")
	os.WriteFile(filePath, []byte("fake audio content"), 0644)

	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("expected POST, got %s", r.Method)
		}
		expected := "/api/v1/cli/stations/station-uuid/media"
		if r.URL.Path != expected {
			t.Errorf("expected %s, got %s", expected, r.URL.Path)
		}

		ct := r.Header.Get("Content-Type")
		if !strings.HasPrefix(ct, "multipart/form-data") {
			t.Errorf("expected multipart, got %s", ct)
		}

		if err := r.ParseMultipartForm(10 << 20); err != nil {
			t.Fatal(err)
		}

		file, handler, err := r.FormFile("file")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if handler.Filename != "test.mp3" {
			t.Errorf("expected test.mp3, got %s", handler.Filename)
		}

		folder := r.FormValue("folder")
		if folder != "Music" {
			t.Errorf("expected folder Music, got %s", folder)
		}

		json.NewEncoder(w).Encode(map[string]interface{}{
			"data": MediaItem{
				ID:       1,
				Filename: "test.mp3",
				Folder:   "Music",
				Size:     17,
			},
		})
	})
	defer srv.Close()

	result, err := client.UploadMedia(context.Background(), "station-uuid", UploadMediaInput{
		FilePath: filePath,
		Folder:   "Music",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Success {
		t.Fatalf("upload failed: %s", result.Error)
	}
	if result.Media == nil || result.Media.Filename != "test.mp3" {
		t.Errorf("unexpected media result: %+v", result.Media)
	}
}

func TestUploadMediaWithJingle(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "jingle.mp3")
	os.WriteFile(filePath, []byte("jingle content"), 0644)

	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		r.ParseMultipartForm(10 << 20)

		if r.FormValue("is_jingle") != "true" {
			t.Error("expected is_jingle=true")
		}

		json.NewEncoder(w).Encode(map[string]interface{}{
			"data": MediaItem{ID: 1, Filename: "jingle.mp3", IsJingle: true},
		})
	})
	defer srv.Close()

	result, _ := client.UploadMedia(context.Background(), "station-uuid", UploadMediaInput{
		FilePath: filePath,
		IsJingle: true,
	})
	if !result.Success {
		t.Fatal("upload should succeed")
	}
	if result.Media == nil || !result.Media.IsJingle {
		t.Error("expected jingle media")
	}
}

func TestUploadMediaRootNoFolder(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "root.mp3")
	os.WriteFile(filePath, []byte("root content"), 0644)

	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		r.ParseMultipartForm(10 << 20)

		folder := r.FormValue("folder")
		if folder != "" {
			t.Errorf("expected empty folder for root upload, got %q", folder)
		}

		jingle := r.FormValue("is_jingle")
		if jingle != "" {
			t.Errorf("expected no jingle for root upload, got %q", jingle)
		}

		json.NewEncoder(w).Encode(map[string]interface{}{
			"data": MediaItem{ID: 1, Filename: "root.mp3"},
		})
	})
	defer srv.Close()

	result, _ := client.UploadMedia(context.Background(), "station-uuid", UploadMediaInput{
		FilePath: filePath,
	})
	if !result.Success {
		t.Fatal("upload should succeed")
	}
}

func TestUploadMediaStreamedRetriesWithFreshBody(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "retry.mp3")
	if err := os.WriteFile(filePath, []byte("complete audio payload"), 0644); err != nil {
		t.Fatal(err)
	}

	var attempts int
	var idempotencyKey string
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			t.Error("missing Idempotency-Key header")
		}
		if idempotencyKey == "" {
			idempotencyKey = key
		} else if key != idempotencyKey {
			t.Errorf("idempotency key changed between attempts: %q != %q", key, idempotencyKey)
		}

		file, _, err := r.FormFile("file")
		if err != nil {
			t.Errorf("attempt %d has invalid multipart body: %v", attempts, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		payload, err := io.ReadAll(file)
		_ = file.Close()
		if err != nil {
			t.Fatal(err)
		}
		if string(payload) != "complete audio payload" {
			t.Errorf("attempt %d sent %q", attempts, string(payload))
		}

		if attempts == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"data": MediaItem{ID: 1, Filename: "retry.mp3"},
		})
	})
	defer srv.Close()

	result, err := client.UploadMediaStreamed(context.Background(), "station-uuid", UploadMediaInput{FilePath: filePath})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Success {
		t.Fatalf("upload failed: %s", result.Error)
	}
	if attempts != 2 {
		t.Fatalf("expected two attempts, got %d", attempts)
	}
}

func TestUploadMediaStreamedDoesNotRetryServerFailure(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "failure.mp3")
	if err := os.WriteFile(filePath, []byte("audio"), 0644); err != nil {
		t.Fatal(err)
	}

	attempts := 0
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusInternalServerError)
	})
	defer srv.Close()

	result, err := client.UploadMediaStreamed(context.Background(), "station-uuid", UploadMediaInput{FilePath: filePath})
	if err != nil {
		t.Fatal(err)
	}
	if result.Success {
		t.Fatal("upload should fail")
	}
	if attempts != 1 {
		t.Fatalf("non-idempotent server failure was retried %d times", attempts)
	}
}

// fakeChunkServer mimics the server's chunk and status endpoints, including resume.
type fakeChunkServer struct {
	t         *testing.T
	payload   []byte
	mu        sync.Mutex
	preloaded map[int]bool
	received  map[int]bool
	attempts  map[int]int
	failFirst map[int]bool
	statusHit int
	uploadID  string
	fields    map[string]string
	track     *MediaItem
	completed bool
}

func newFakeChunkServer(t *testing.T, payload []byte) *fakeChunkServer {
	return &fakeChunkServer{
		t:         t,
		payload:   payload,
		preloaded: map[int]bool{},
		received:  map[int]bool{},
		attempts:  map[int]int{},
		failFirst: map[int]bool{},
		track:     &MediaItem{UUID: "track-uuid", OriginalFilename: "song.mp3", SizeBytes: int64(len(payload))},
	}
}

func (f *fakeChunkServer) totalChunks() int {
	return int((int64(len(f.payload)) + mediaUploadChunkSize - 1) / mediaUploadChunkSize)
}

func (f *fakeChunkServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	parts := strings.Split(r.URL.Path, "/")
	if len(parts) < 9 || parts[4] != "stations" || parts[6] != "media" || parts[7] != "uploads" {
		f.t.Errorf("unexpected upload path: %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f.uploadID = parts[8]
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(f.uploadID) {
		f.t.Errorf("upload ID is not a UUID: %q", f.uploadID)
	}

	if r.Method == http.MethodGet {
		f.statusHit++
		chunks := []int{}
		for index := 0; index < f.totalChunks(); index++ {
			if f.preloaded[index] || f.received[index] {
				chunks = append(chunks, index)
			}
		}
		data := map[string]interface{}{"upload_id": f.uploadID, "received_chunks": chunks, "bytes_received": 0, "complete": f.completed}
		if f.completed {
			data["track"] = f.track
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": data})
		return
	}

	if len(parts) != 10 || parts[9] != "chunks" {
		f.t.Errorf("unexpected chunk path: %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if err := r.ParseMultipartForm(6 << 20); err != nil {
		f.t.Errorf("invalid multipart request: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	chunkIndex, err := strconv.Atoi(r.FormValue("chunk_index"))
	if err != nil {
		f.t.Fatalf("invalid chunk index: %v", err)
	}
	f.attempts[chunkIndex]++

	if r.Header.Get("Idempotency-Key") != fmt.Sprintf("%s:%d", f.uploadID, chunkIndex) {
		f.t.Errorf("unexpected idempotency key %q", r.Header.Get("Idempotency-Key"))
	}
	chunk, _, err := r.FormFile("chunk")
	if err != nil {
		f.t.Fatalf("missing chunk: %v", err)
	}
	chunkPayload, _ := io.ReadAll(chunk)
	_ = chunk.Close()
	offset := int64(chunkIndex) * mediaUploadChunkSize
	end := min(offset+mediaUploadChunkSize, int64(len(f.payload)))
	if !bytes.Equal(chunkPayload, f.payload[offset:end]) {
		f.t.Errorf("chunk %d payload does not match source", chunkIndex)
	}
	if r.FormValue("chunk_size") != strconv.FormatInt(mediaUploadChunkSize, 10) || r.FormValue("total_chunks") != strconv.Itoa(f.totalChunks()) || r.FormValue("total_size") != strconv.Itoa(len(f.payload)) {
		f.t.Errorf("incorrect chunk shape: %v", r.MultipartForm.Value)
	}
	f.fields = map[string]string{}
	for key, values := range r.MultipartForm.Value {
		f.fields[key] = values[0]
	}

	if f.failFirst[chunkIndex] && f.attempts[chunkIndex] == 1 {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	f.received[chunkIndex] = true
	stored := map[int]bool{}
	for index := range f.preloaded {
		stored[index] = true
	}
	for index := range f.received {
		stored[index] = true
	}
	var bytesReceived int64
	for index := range stored {
		bytesReceived += min(mediaUploadChunkSize, int64(len(f.payload))-int64(index)*mediaUploadChunkSize)
	}
	f.completed = len(stored) == f.totalChunks()

	data := map[string]interface{}{
		"upload_id":       f.uploadID,
		"chunk_index":     chunkIndex,
		"chunks_received": len(stored),
		"total_chunks":    f.totalChunks(),
		"bytes_received":  bytesReceived,
		"total_size":      len(f.payload),
		"complete":        f.completed,
	}
	status := http.StatusOK
	if f.completed {
		status = http.StatusCreated
		data["track"] = f.track
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": data})
}

func writeChunkTestFile(t *testing.T, name string, size int64) (string, []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	payload := make([]byte, size)
	for index := range payload {
		payload[index] = byte(index % 251)
	}
	if err := os.WriteFile(path, payload, 0644); err != nil {
		t.Fatal(err)
	}
	return path, payload
}

func TestUploadMediaChunkedSendsChunksInParallelWithRetriesAndProgress(t *testing.T) {
	filePath, payload := writeChunkTestFile(t, "song.mp3", 3*mediaUploadChunkSize+137)
	fake := newFakeChunkServer(t, payload)
	fake.failFirst[0] = true
	srv, client := testServer(fake.handle)
	defer srv.Close()

	var (
		progressMu sync.Mutex
		progress   []UploadProgress
	)
	result, err := client.UploadMediaChunked(context.Background(), "station-uuid", UploadMediaInput{
		FilePath:   filePath,
		Folder:     "Jingles",
		IsJingle:   true,
		JingleType: "sweeper",
	}, func(update UploadProgress) {
		progressMu.Lock()
		progress = append(progress, update)
		progressMu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Success {
		t.Fatalf("chunked upload failed: %s", result.Error)
	}
	if result.Media == nil || result.Media.UUID != "track-uuid" {
		t.Fatalf("unexpected media response: %+v", result.Media)
	}
	if fake.attempts[0] != 2 || fake.attempts[1] != 1 || fake.attempts[2] != 1 || fake.attempts[3] != 1 {
		t.Fatalf("unexpected attempts: %+v", fake.attempts)
	}
	if fake.fields["filename"] != "song.mp3" || fake.fields["mime_type"] != "audio/mpeg" || fake.fields["folder"] != "Jingles" || fake.fields["is_jingle"] != "true" || fake.fields["jingle_type"] != "sweeper" {
		t.Fatalf("incorrect upload metadata: %v", fake.fields)
	}
	last := progress[len(progress)-1]
	if last.BytesReceived != int64(len(payload)) || !last.Complete {
		t.Fatalf("unexpected final progress: %+v", last)
	}
}

func TestUploadMediaChunkedResumesFromServerState(t *testing.T) {
	filePath, payload := writeChunkTestFile(t, "song.mp3", 3*mediaUploadChunkSize+10)
	fake := newFakeChunkServer(t, payload)
	fake.preloaded[0] = true
	fake.preloaded[2] = true
	srv, client := testServer(fake.handle)
	defer srv.Close()

	var firstProgress UploadProgress
	var seen bool
	result, err := client.UploadMediaChunked(context.Background(), "station-uuid", UploadMediaInput{FilePath: filePath}, func(update UploadProgress) {
		if !seen {
			firstProgress, seen = update, true
		}
	})
	if err != nil || !result.Success {
		t.Fatalf("resumed upload failed: %v %+v", err, result)
	}
	if fake.attempts[0] != 0 || fake.attempts[2] != 0 || fake.attempts[1] != 1 || fake.attempts[3] != 1 {
		t.Fatalf("only missing chunks should be sent: %+v", fake.attempts)
	}
	if result.ResumedChunks != 2 {
		t.Fatalf("expected 2 resumed chunks, got %d", result.ResumedChunks)
	}
	if firstProgress.BytesReceived != mediaUploadChunkSize*2 {
		t.Fatalf("resume should report already-stored bytes first: %+v", firstProgress)
	}
}

func TestUploadMediaChunkedResendsLastChunkWhenCompletionWasLost(t *testing.T) {
	filePath, payload := writeChunkTestFile(t, "song.mp3", 2*mediaUploadChunkSize)
	fake := newFakeChunkServer(t, payload)
	fake.preloaded[0] = true
	fake.preloaded[1] = true
	srv, client := testServer(fake.handle)
	defer srv.Close()

	result, err := client.UploadMediaChunked(context.Background(), "station-uuid", UploadMediaInput{FilePath: filePath}, nil)
	if err != nil || !result.Success {
		t.Fatalf("upload failed: %v %+v", err, result)
	}
	if fake.attempts[1] != 1 || fake.attempts[0] != 0 {
		t.Fatalf("expected only the last chunk to be resent: %+v", fake.attempts)
	}
}

func TestUploadMediaChunkedReturnsExistingTrackWhenAlreadyComplete(t *testing.T) {
	filePath, payload := writeChunkTestFile(t, "song.mp3", mediaUploadChunkSize+1)
	fake := newFakeChunkServer(t, payload)
	fake.completed = true
	srv, client := testServer(fake.handle)
	defer srv.Close()

	result, err := client.UploadMediaChunked(context.Background(), "station-uuid", UploadMediaInput{FilePath: filePath}, nil)
	if err != nil || !result.Success || result.Media == nil || result.Media.UUID != "track-uuid" {
		t.Fatalf("unexpected result: %v %+v", err, result)
	}
	if !result.AlreadyUploaded || result.ResumedChunks != 0 {
		t.Fatalf("expected an already-uploaded result: %+v", result)
	}
	if len(fake.attempts) != 0 {
		t.Fatalf("no chunks should be sent for a completed upload: %+v", fake.attempts)
	}
}

func TestResumableUploadIDIsStableAndSensitiveToDestination(t *testing.T) {
	filePath, _ := writeChunkTestFile(t, "song.mp3", 10)
	info, err := os.Stat(filePath)
	if err != nil {
		t.Fatal(err)
	}
	base := UploadMediaInput{FilePath: filePath, Folder: "Music"}
	first := resumableUploadID("station", base, info)
	if first != resumableUploadID("station", base, info) {
		t.Fatal("upload ID should be stable")
	}
	for name, other := range map[string]string{
		"station": resumableUploadID("other", base, info),
		"folder":  resumableUploadID("station", UploadMediaInput{FilePath: filePath, Folder: "Jingles"}, info),
		"jingle":  resumableUploadID("station", UploadMediaInput{FilePath: filePath, Folder: "Music", IsJingle: true}, info),
	} {
		if other == first {
			t.Errorf("upload ID should change with %s", name)
		}
	}
}

func TestUploadMediaChunkedRejectsEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.mp3")
	if err := os.WriteFile(path, nil, 0644); err != nil {
		t.Fatal(err)
	}

	client := NewClient("test-key")
	result, err := client.UploadMediaChunked(context.Background(), "station-uuid", UploadMediaInput{FilePath: path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Success || !strings.Contains(strings.ToLower(result.Error), "empty") {
		t.Fatalf("expected empty-file failure, got %+v", result)
	}
}

func TestBearerHeaderEveryRequest(t *testing.T) {
	reqCount := 0
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		reqCount++
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("request %d: missing auth header", reqCount)
		}
		w.WriteHeader(429)
	})
	defer srv.Close()

	client.retryCfg.MaxRetries = 2
	client.retryCfg.InitialBackoff = 1 * time.Millisecond

	client.ListStations(context.Background())
	if reqCount < 2 {
		t.Errorf("expected at least 2 requests, got %d", reqCount)
	}
}

func TestNetworkFailure(t *testing.T) {
	client := NewClient("test-key",
		WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("synthetic network failure")
		})}),
		WithLimiter(rate.NewLimiter(rate.Inf, 1)),
		WithRetryConfig(RetryConfig{MaxRetries: 0}),
	)

	_, err := client.ListStations(context.Background())
	if err == nil {
		t.Fatal("expected network error")
	}
	ae := AsAPIError(err)
	if ae == nil || ae.Code != ErrNetwork {
		t.Errorf("expected ErrNetwork, got %v", ae)
	}
}

func TestTLSCertificateFailureIsSpecificAndNotRetried(t *testing.T) {
	attempts := 0
	client := NewClient("test-key",
		WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			attempts++
			return nil, x509.UnknownAuthorityError{}
		})}),
		WithLimiter(rate.NewLimiter(rate.Inf, 1)),
		WithRetryConfig(RetryConfig{MaxRetries: 5}),
	)

	_, err := client.ListStations(context.Background())
	apiErr := AsAPIError(err)
	if apiErr == nil {
		t.Fatal("expected API error")
	}
	if apiErr.Code != ErrTLSCertificate {
		t.Fatalf("expected %s, got %s", ErrTLSCertificate, apiErr.Code)
	}
	if !strings.Contains(strings.ToLower(apiErr.FriendlyMessage()), "certificate") {
		t.Fatalf("friendly message does not explain certificate failure: %q", apiErr.FriendlyMessage())
	}
	if attempts != 1 {
		t.Fatalf("certificate failure should not be retried, got %d attempts", attempts)
	}
}

func TestHTTPSWithoutTLSServerIsSpecific(t *testing.T) {
	client := NewClient("test-key",
		WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("http: server gave HTTP response to HTTPS client")
		})}),
		WithLimiter(rate.NewLimiter(rate.Inf, 1)),
	)

	_, err := client.ListStations(context.Background())
	apiErr := AsAPIError(err)
	if apiErr == nil || apiErr.Code != ErrTLSCertificate {
		t.Fatalf("expected TLS-specific error, got %v", err)
	}
}

func TestAsAPIErrorFindsWrappedError(t *testing.T) {
	original := NewAPIError(ErrTLSCertificate, 0, "certificate failed", x509.UnknownAuthorityError{})
	wrapper := fmt.Errorf("request wrapper: %w", original)
	if got := AsAPIError(wrapper); got != original {
		t.Fatalf("expected wrapped API error, got %#v", got)
	}
}

func TestDefaultClientTimeoutSupportsLongUploads(t *testing.T) {
	client := NewClient("test-key")
	if client.httpClient.Timeout <= 60*time.Second {
		t.Fatalf("default timeout must exceed 60 seconds, got %s", client.httpClient.Timeout)
	}
}

func TestFriendlyErrorMessage(t *testing.T) {
	err := NewAPIError(ErrAuthFailed, 401, "invalid", nil)
	msg := err.FriendlyMessage()
	if msg == "" {
		t.Error("expected non-empty friendly message")
	}
	if strings.Contains(msg, "test-key") {
		t.Error("friendly message should not contain API key")
	}
}

func TestKeyNotInError(t *testing.T) {
	err := NewAPIError(ErrAuthFailed, 401, "invalid key", fmt.Errorf("underlying"))
	errStr := err.Error()
	if strings.Contains(errStr, "test-key") {
		t.Error("error string should not contain API key")
	}
}

func TestRateLimiterShared(t *testing.T) {
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(StationsResponse{Data: []Station{}})
	})
	defer srv.Close()

	ctx := context.Background()
	done := make(chan struct{})

	go func() {
		client.ListStations(ctx)
		client.ListStations(ctx)
		client.ListStations(ctx)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("rate limiter appears to be blocking")
	}
}

func TestExistingMediaAsksInBatchesAndRetries(t *testing.T) {
	var (
		batches []int
		failed  bool
	)
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/cli/stations/uuid-1/media/existing" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if !failed {
			failed = true
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var body struct {
			Hashes []string `json:"hashes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("invalid body: %v", err)
		}
		batches = append(batches, len(body.Hashes))
		_ = json.NewEncoder(w).Encode(map[string][]string{"data": body.Hashes[:1]})
	})
	defer srv.Close()

	hashes := make([]string, 1001)
	for i := range hashes {
		hashes[i] = fmt.Sprintf("%064x", i)
	}
	existing, err := client.ExistingMedia(context.Background(), "uuid-1", hashes)
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) != 2 || batches[0] != 1000 || batches[1] != 1 {
		t.Fatalf("unexpected batches: %v", batches)
	}
	if len(existing) != 2 || !existing[hashes[0]] || !existing[hashes[1000]] {
		t.Fatalf("unexpected matches: %v", existing)
	}
}

func TestExistingMediaExplainsAnOlderServer(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		srv, client := testServer(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) })
		_, err := client.ExistingMedia(context.Background(), "uuid-1", []string{"abc"})
		srv.Close()
		if apiErr := AsAPIError(err); apiErr == nil || !strings.Contains(apiErr.FriendlyMessage(), "Update the server") {
			t.Errorf("status %d: unexpected error %v", status, err)
		}
	}
}

func TestUploadsFollowTheServersUploadLimit(t *testing.T) {
	limit := "600"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Limit", limit)
		_, _ = io.WriteString(w, `{"data":{}}`)
	}))
	defer srv.Close()
	client := NewClient("test-key", WithBaseURL(srv.URL))

	if _, err := client.ListStations(context.Background()); err == nil && client.uploadLimiter.Limit() != 1 {
		t.Fatal("a general request changed the upload pace")
	}
	if _, err := client.UploadStatus(context.Background(), "uuid-1", "upload-1"); err != nil {
		t.Fatal(err)
	}
	if client.uploadLimiter.Limit() != 10 || client.limiter.Limit() != 1 {
		t.Fatalf("unexpected pace: uploads %v, other %v", client.uploadLimiter.Limit(), client.limiter.Limit())
	}

	limit = "60"
	if _, err := client.UploadStatus(context.Background(), "uuid-1", "upload-1"); err != nil {
		t.Fatal(err)
	}
	if client.uploadLimiter.Limit() != 1 {
		t.Fatalf("expected to slow down, got %v", client.uploadLimiter.Limit())
	}
}
