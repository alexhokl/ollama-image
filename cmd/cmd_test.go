package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ollama/ollama/api"
)

// fakeOllama is an httptest server standing in for the Ollama API.
type fakeOllama struct {
	server *httptest.Server

	mu       sync.Mutex
	requests []api.GenerateRequest
}

// newFakeOllama starts a fake Ollama server that replies to /api/generate
// with the given status and body, and points OLLAMA_HOST at it.
func newFakeOllama(t *testing.T, status int, body string) *fakeOllama {
	t.Helper()
	f := &fakeOllama{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/generate" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req api.GenerateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, req)
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(f.server.Close)
	t.Setenv("OLLAMA_HOST", f.server.URL)
	return f
}

func (f *fakeOllama) received() []api.GenerateRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]api.GenerateRequest(nil), f.requests...)
}

// streamBody builds an NDJSON streaming response from the given chunks.
func streamBody(chunks ...string) string {
	var b strings.Builder
	for i, c := range chunks {
		resp := api.GenerateResponse{Response: c, Done: i == len(chunks)-1}
		bts, _ := json.Marshal(resp)
		b.Write(bts)
		b.WriteByte('\n')
	}
	return b.String()
}

// isolateEnv keeps the config lookup inside a temporary directory.
func isolateEnv(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
}

// writeImage writes fake image bytes to a file in a temporary directory.
func writeImage(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "image.png")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write image: %v", err)
	}
	return path
}

// captureStdout runs fn and returns what it wrote to os.Stdout.
func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	orig := os.Stdout
	os.Stdout = w

	done := make(chan string)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()

	runErr := fn()
	os.Stdout = orig
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out, runErr
}

// execute runs the root command with the given arguments.
func execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	rootCmd.SetArgs(args)
	var stderr bytes.Buffer
	rootCmd.SetErr(&stderr)
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetErr(nil)
	})
	return captureStdout(t, func() error {
		_, err := rootCmd.ExecuteC()
		return err
	})
}

func TestRootCommandRegistersSubcommands(t *testing.T) {
	want := map[string]bool{"ask": false, "describe": false}
	for _, c := range rootCmd.Commands() {
		if _, ok := want[c.Name()]; ok {
			want[c.Name()] = true
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("subcommand %q not registered", name)
		}
	}
	if rootCmd.PersistentFlags().Lookup("config") == nil {
		t.Error("persistent flag --config not defined")
	}
	if !rootCmd.SilenceUsage {
		t.Error("SilenceUsage should be true")
	}
}

func TestSubcommandFlagDefaults(t *testing.T) {
	tests := []struct {
		name     string
		flags    map[string]string
		required []string
	}{
		{
			name:     "ask",
			flags:    map[string]string{"model": "llava:13b", "file": "", "question": ""},
			required: []string{"file", "question"},
		},
		{
			name:     "describe",
			flags:    map[string]string{"model": "llava:13b", "file": ""},
			required: []string{"file"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _, err := rootCmd.Find([]string{tt.name})
			if err != nil {
				t.Fatalf("find %s: %v", tt.name, err)
			}
			for flag, def := range tt.flags {
				f := c.Flags().Lookup(flag)
				if f == nil {
					t.Fatalf("flag --%s not defined", flag)
				}
				if f.DefValue != def {
					t.Errorf("flag --%s default = %q, want %q", flag, f.DefValue, def)
				}
			}
			for _, flag := range tt.required {
				f := c.Flags().Lookup(flag)
				if _, ok := f.Annotations["cobra_annotation_bash_completion_one_required_flag"]; !ok {
					t.Errorf("flag --%s should be required", flag)
				}
			}
		})
	}
}

func TestAsk(t *testing.T) {
	isolateEnv(t)
	resetFlags(t)
	img := []byte("fake-png-bytes")
	path := writeImage(t, img)
	fake := newFakeOllama(t, http.StatusOK, streamBody("A ", "cat", "."))

	out, err := execute(t, "ask", "-f", path, "-q", "What is this?", "-m", "test-model")
	if err != nil {
		t.Fatalf("ask: unexpected error: %v", err)
	}
	if out != "A cat.\n" {
		t.Errorf("output = %q, want %q", out, "A cat.\n")
	}

	reqs := fake.received()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	req := reqs[0]
	if req.Model != "test-model" {
		t.Errorf("model = %q, want %q", req.Model, "test-model")
	}
	if req.Prompt != "What is this?" {
		t.Errorf("prompt = %q, want %q", req.Prompt, "What is this?")
	}
	if len(req.Images) != 1 || !bytes.Equal(req.Images[0], img) {
		t.Errorf("images = %v, want one image with %q", req.Images, img)
	}
}

func TestDescribe(t *testing.T) {
	isolateEnv(t)
	resetFlags(t)
	img := []byte("another-image")
	path := writeImage(t, img)
	fake := newFakeOllama(t, http.StatusOK, streamBody("A dog", " running."))

	out, err := execute(t, "describe", "-f", path, "-m", "describe-model")
	if err != nil {
		t.Fatalf("describe: unexpected error: %v", err)
	}
	if out != "A dog running.\n" {
		t.Errorf("output = %q, want %q", out, "A dog running.\n")
	}

	reqs := fake.received()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	req := reqs[0]
	if req.Model != "describe-model" {
		t.Errorf("model = %q, want %q", req.Model, "describe-model")
	}
	if req.Prompt != "describe this image" {
		t.Errorf("prompt = %q, want %q", req.Prompt, "describe this image")
	}
	if len(req.Images) != 1 || !bytes.Equal(req.Images[0], img) {
		t.Errorf("images = %v, want one image with %q", req.Images, img)
	}
}

func TestCommandErrors(t *testing.T) {
	tests := []struct {
		name       string
		args       func(imgPath, missing string) []string
		status     int
		body       string
		wantErr    string
		wantNoReqs bool
	}{
		{
			name:       "ask missing required flags",
			args:       func(_, _ string) []string { return []string{"ask"} },
			wantErr:    "required flag",
			wantNoReqs: true,
		},
		{
			name:       "describe missing required flag",
			args:       func(_, _ string) []string { return []string{"describe"} },
			wantErr:    "required flag",
			wantNoReqs: true,
		},
		{
			name: "ask missing file",
			args: func(_, missing string) []string {
				return []string{"ask", "-f", missing, "-q", "q"}
			},
			wantErr:    "no such file",
			wantNoReqs: true,
		},
		{
			name: "describe missing file",
			args: func(_, missing string) []string {
				return []string{"describe", "-f", missing}
			},
			wantErr:    "no such file",
			wantNoReqs: true,
		},
		{
			name: "ask server error",
			args: func(img, _ string) []string {
				return []string{"ask", "-f", img, "-q", "q"}
			},
			status:  http.StatusNotFound,
			body:    `{"error":"model 'llava:13b' not found"}`,
			wantErr: "not found",
		},
		{
			name: "describe server error",
			args: func(img, _ string) []string {
				return []string{"describe", "-f", img}
			},
			status:  http.StatusInternalServerError,
			body:    `{"error":"boom"}`,
			wantErr: "boom",
		},
		{
			name: "ask stream error",
			args: func(img, _ string) []string {
				return []string{"ask", "-f", img, "-q", "q"}
			},
			status:  http.StatusOK,
			body:    `{"error":"stream failed"}` + "\n",
			wantErr: "stream failed",
		},
		{
			name: "describe stream error",
			args: func(img, _ string) []string {
				return []string{"describe", "-f", img}
			},
			status:  http.StatusOK,
			body:    `{"error":"stream failed"}` + "\n",
			wantErr: "stream failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateEnv(t)
			resetFlags(t)
			status := tt.status
			if status == 0 {
				status = http.StatusOK
			}
			fake := newFakeOllama(t, status, tt.body)
			img := writeImage(t, []byte("img"))
			missing := filepath.Join(t.TempDir(), "missing.png")

			_, err := execute(t, tt.args(img, missing)...)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err, tt.wantErr)
			}
			if tt.wantNoReqs && len(fake.received()) != 0 {
				t.Errorf("requests = %d, want 0", len(fake.received()))
			}
		})
	}
}

func TestExecuteLogsError(t *testing.T) {
	isolateEnv(t)
	resetFlags(t)
	newFakeOllama(t, http.StatusOK, "")
	missing := filepath.Join(t.TempDir(), "missing.png")
	rootCmd.SetArgs([]string{"describe", "-f", missing})
	rootCmd.SetErr(io.Discard)
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetErr(nil)
	})

	// Execute must not panic or exit; it only logs the error.
	_, _ = captureStdout(t, func() error {
		Execute()
		return nil
	})
}

// resetFlags clears flag values and "changed" state left by earlier runs, so
// that required-flag checks behave as on a fresh invocation.
func resetFlags(t *testing.T) {
	t.Helper()
	for _, name := range []string{"ask", "describe"} {
		c, _, err := rootCmd.Find([]string{name})
		if err != nil {
			t.Fatalf("find %s: %v", name, err)
		}
		for _, flag := range []string{"model", "file", "question"} {
			f := c.Flags().Lookup(flag)
			if f == nil {
				continue
			}
			if err := f.Value.Set(f.DefValue); err != nil {
				t.Fatalf("reset --%s: %v", flag, err)
			}
			f.Changed = false
		}
	}
}
