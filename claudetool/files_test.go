package claudetool

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"

	"shelley.exe.dev/llm"
)

// memFiles is a FileBackend in memory whose paths live under /src; it names
// no path but the one it is given.
type memFiles struct {
	mu       sync.Mutex
	files    map[string][]byte
	readOnly bool
}

func newMemFiles(files map[string]string) *memFiles {
	m := &memFiles{files: map[string][]byte{}}
	for name, text := range files {
		m.files[name] = []byte(text)
	}
	return m
}

func (m *memFiles) info(name string, data []byte) FileInfo {
	return FileInfo{Path: name, Size: int64(len(data)), Mode: 0o644, Version: versionOf(data)}
}

func (m *memFiles) isDir(name string) bool {
	for file := range m.files {
		if strings.HasPrefix(file, name+"/") {
			return true
		}
	}
	return name == "/src"
}

func (m *memFiles) Stat(_ context.Context, name string) (FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if data, ok := m.files[name]; ok {
		return m.info(name, data), nil
	}
	if m.isDir(name) {
		return FileInfo{Path: name, Mode: fs.ModeDir | 0o755, IsDir: true}, nil
	}
	return FileInfo{}, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
}

func (m *memFiles) ReadFile(_ context.Context, name string) ([]byte, FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.files[name]
	if !ok {
		return nil, FileInfo{}, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return data, m.info(name, data), nil
}

func (m *memFiles) ReadDir(_ context.Context, name string) ([]FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var infos []FileInfo
	for file, data := range m.files {
		if path.Dir(file) == name {
			infos = append(infos, m.info(file, data))
		}
	}
	return infos, nil
}

func (m *memFiles) WriteFile(_ context.Context, name string, data []byte, mode fs.FileMode, expect Version) (FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.readOnly {
		return FileInfo{}, &fs.PathError{Op: "open", Path: name, Err: syscall.EROFS}
	}
	current, ok := m.files[name]
	switch {
	case ok && expect == NoVersion:
		return FileInfo{}, &fs.PathError{Op: "create", Path: name, Err: fs.ErrExist}
	case ok && versionOf(current) != expect, !ok && expect != NoVersion:
		return FileInfo{}, ErrStale
	}
	m.files[name] = append([]byte(nil), data...)
	return m.info(name, data), nil
}

func (m *memFiles) Remove(_ context.Context, name string, expect Version) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.readOnly {
		return &fs.PathError{Op: "remove", Path: name, Err: syscall.EROFS}
	}
	current, ok := m.files[name]
	switch {
	case !ok:
		return &fs.PathError{Op: "remove", Path: name, Err: fs.ErrNotExist}
	case versionOf(current) != expect:
		return ErrStale
	}
	delete(m.files, name)
	return nil
}

func (m *memFiles) names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var names []string
	for name := range m.files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (m *memFiles) text(name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return string(m.files[name])
}

func TestHostFileBackendWriteFileStale(t *testing.T) {
	ctx := t.Context()
	files := NewHostFileBackend()
	name := filepath.Join(t.TempDir(), "sub", "f.txt")
	info, err := files.WriteFile(ctx, name, []byte("one"), 0o600, NoVersion)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := files.WriteFile(ctx, name, []byte("two"), 0o600, info.Version); err != nil {
		t.Fatal(err)
	}
	// info.Version is now stale.
	if _, err := files.WriteFile(ctx, name, []byte("three"), 0o600, info.Version); !errors.Is(err, ErrStale) {
		t.Fatalf("stale write: error %v, want ErrStale", err)
	}
	if got, _ := os.ReadFile(name); string(got) != "two" {
		t.Errorf("file = %q after stale write, want unchanged %q", got, "two")
	}
}

func TestHostFileBackendNoVersionIsCreateOnly(t *testing.T) {
	ctx := t.Context()
	files := NewHostFileBackend()
	name := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(name, []byte("there"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := files.WriteFile(ctx, name, []byte("new"), 0o600, NoVersion); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("create over existing: error %v, want fs.ErrExist", err)
	}
	if got, _ := os.ReadFile(name); string(got) != "there" {
		t.Errorf("file = %q, want unchanged", got)
	}
}

func TestHostFileBackendRemoveStale(t *testing.T) {
	ctx := t.Context()
	files := NewHostFileBackend()
	name := filepath.Join(t.TempDir(), "f.txt")
	info, err := files.WriteFile(ctx, name, []byte("one"), 0o600, NoVersion)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := files.Remove(ctx, name, info.Version); !errors.Is(err, ErrStale) {
		t.Fatalf("stale remove: error %v, want ErrStale", err)
	}
	if got, err := os.ReadFile(name); err != nil || string(got) != "two" {
		t.Errorf("file = %q, %v after stale remove, want kept", got, err)
	}
	if err := files.Remove(ctx, filepath.Join(filepath.Dir(name), "missing"), NoVersion); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("remove missing: error %v, want fs.ErrNotExist", err)
	}
}

func runPatchTool(t *testing.T, profile string, files FileBackend, input string) llm.ToolOut {
	t.Helper()
	patch := &PatchTool{WorkingDir: NewMutableWorkingDir("/src"), Profile: profile, Files: files}
	return patch.Tool().Run(t.Context(), json.RawMessage(input))
}

func TestPatchThroughFileBackend(t *testing.T) {
	hostDir := t.TempDir()
	for _, tt := range []struct{ profile, input string }{
		{"simple", `{"path":"a.txt","edits":[{"oldText":"one","newText":"1"}],"append":"end\n"}`},
		{"nested", `{"path":"/src/a.txt","patches":[{"operation":"replace","oldText":"one","newText":"1"},{"operation":"append_eof","newText":"end\n"}]}`},
	} {
		t.Run(tt.profile, func(t *testing.T) {
			files := newMemFiles(map[string]string{"/src/a.txt": "one\n"})
			if out := runPatchTool(t, tt.profile, files, tt.input); out.Error != nil {
				t.Fatal(out.Error)
			}
			if got := files.text("/src/a.txt"); got != "1\nend\n" {
				t.Errorf("a.txt = %q", got)
			}
			out := runPatchTool(t, tt.profile, files, strings.Replace(tt.input, "a.txt", "new/b.txt", 1))
			if tt.profile == "simple" && out.Error == nil {
				t.Error("simple edit of a missing file succeeded")
			}
		})
	}
	if entries, _ := os.ReadDir(hostDir); len(entries) != 0 {
		t.Errorf("host dir touched: %v", entries)
	}
}

func TestPatchThroughFileBackendStale(t *testing.T) {
	files := newMemFiles(map[string]string{"/src/a.txt": "one\n"})
	stale := &staleOnWrite{memFiles: files}
	out := runPatchTool(t, "simple", stale, `{"path":"a.txt","edits":[{"oldText":"one","newText":"1"}]}`)
	if out.Error == nil || !strings.Contains(out.Error.Error(), "file changed since it was read; reread and retry") {
		t.Fatalf("error %v, want stale message", out.Error)
	}
	if got := files.text("/src/a.txt"); got != "other\n" {
		t.Errorf("a.txt = %q, want the concurrent write kept", got)
	}
}

// staleOnWrite changes the file between the tool's read and its write.
type staleOnWrite struct{ *memFiles }

func (s *staleOnWrite) WriteFile(ctx context.Context, name string, data []byte, mode fs.FileMode, expect Version) (FileInfo, error) {
	s.mu.Lock()
	s.files[name] = []byte("other\n")
	s.mu.Unlock()
	return s.memFiles.WriteFile(ctx, name, data, mode, expect)
}

func TestApplyPatchThroughFileBackend(t *testing.T) {
	files := newMemFiles(map[string]string{
		"/src/edit.txt": "before\nkeep\n",
		"/src/gone.txt": "bye\n",
		"/src/old.txt":  "moving\n",
	})
	input := `*** Begin Patch
*** Update File: edit.txt
@@
-before
+after
 keep
*** Add File: sub/added.txt
+new file
*** Delete File: gone.txt
*** Update File: old.txt
*** Move to: moved/new.txt
@@
-moving
+moved
*** End Patch
`
	raw, _ := json.Marshal(applyPatchInput{Input: input})
	patch := &PatchTool{WorkingDir: NewMutableWorkingDir("/src"), Profile: "codex_apply_patch", Files: files}
	if out := patch.Tool().Run(t.Context(), raw); out.Error != nil {
		t.Fatal(out.Error)
	}
	want := []string{"/src/edit.txt", "/src/moved/new.txt", "/src/sub/added.txt"}
	if got := files.names(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("files = %v, want %v", got, want)
	}
	for name, text := range map[string]string{"/src/edit.txt": "after\nkeep\n", "/src/sub/added.txt": "new file\n", "/src/moved/new.txt": "moved\n"} {
		if got := files.text(name); got != text {
			t.Errorf("%s = %q, want %q", name, got, text)
		}
	}
}

// pathPattern finds the absolute paths in a tool's text.
var pathPattern = regexp.MustCompile(`/[A-Za-z0-9_.\-/]+`)

func TestFileBackendToolsShowOnlyBackendPaths(t *testing.T) {
	ctx := t.Context()
	hostDir := t.TempDir()
	files := newMemFiles(map[string]string{"/src/a.txt": "one\n", "/src/dir/f.txt": "x"})
	var texts []string
	record := func(out llm.ToolOut) {
		var text string
		if out.Error != nil {
			text = out.Error.Error()
		}
		for _, c := range out.LLMContent {
			text += c.Text
		}
		texts = append(texts, text)
	}
	patch := &PatchTool{WorkingDir: NewMutableWorkingDir("/src"), Profile: "nested", Files: files}
	record(patch.Tool().Run(ctx, json.RawMessage(`{"path":"missing.txt","patches":[{"operation":"replace","oldText":"x","newText":"y"}]}`)))
	record(patch.Tool().Run(ctx, json.RawMessage(`{"path":"a.txt","patches":[{"operation":"replace","oldText":"zzz","newText":"y"}]}`)))
	files.readOnly = true
	record(patch.Tool().Run(ctx, json.RawMessage(`{"path":"a.txt","patches":[{"operation":"replace","oldText":"one","newText":"y"}]}`)))
	record(patch.Tool().Run(ctx, json.RawMessage(`{"path":"new.txt","patches":[{"operation":"overwrite","newText":"y"}]}`)))
	files.readOnly = false

	wd := NewMutableWorkingDir("/src")
	record((&ChangeDirTool{WorkingDir: wd, Files: files}).Tool().Run(ctx, json.RawMessage(`{"path":"nope"}`)))
	record((&ChangeDirTool{WorkingDir: wd, Files: files}).Tool().Run(ctx, json.RawMessage(`{"path":"a.txt"}`)))
	record((&OutputIframeTool{WorkingDir: wd, Files: files}).Tool().Run(ctx, json.RawMessage(`{"path":"nope.html"}`)))
	record(runMessageUser(ctx, files, noMessages{}, nil, "/src", MessageUserInput{Text: "hi", Attachments: []string{"nope.bin"}}))

	for _, text := range texts {
		if strings.Contains(text, hostDir) || strings.Contains(text, os.TempDir()) {
			t.Errorf("output names a host path: %q", text)
		}
		for _, p := range pathPattern.FindAllString(text, -1) {
			if !strings.HasPrefix(p, "/src") {
				t.Errorf("output carries %q, not given by the backend: %q", p, text)
			}
		}
	}
	if len(texts) != 8 {
		t.Fatalf("recorded %d outputs", len(texts))
	}
	for i, text := range texts {
		if text == "" {
			t.Errorf("output %d is empty; want an error or result", i)
		}
	}
}

type fakeSandbox struct{ files FileBackend }

func (fakeSandbox) WorkingDir(context.Context, string) (string, error) { return "/src", nil }
func (fakeSandbox) Wrap(string, string, string) string                 { return "false" }
func (s fakeSandbox) Files(context.Context, string) (FileBackend, error) {
	return s.files, nil
}

func TestToolSetUsesSandboxFiles(t *testing.T) {
	files := newMemFiles(map[string]string{"/src/a.txt": "one\n"})
	ts := NewToolSet(t.Context(), ToolSetConfig{WorkingDir: t.TempDir(), Sandbox: fakeSandbox{files}})
	defer ts.Cleanup()
	for _, tool := range ts.Tools() {
		if tool.Name != PatchName {
			continue
		}
		out := tool.Run(t.Context(), json.RawMessage(`{"path":"a.txt","patches":[{"operation":"replace","oldText":"one","newText":"two"}]}`))
		if out.Error != nil {
			t.Fatal(out.Error)
		}
		if got := files.text("/src/a.txt"); got != "two\n" {
			t.Errorf("a.txt = %q", got)
		}
		return
	}
	t.Fatal("no patch tool")
}
