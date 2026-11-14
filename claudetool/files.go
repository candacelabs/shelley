package claudetool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// Version is a file's content address: the sha256 hex of its bytes.
type Version string

// NoVersion is the version of a file that does not exist.
const NoVersion Version = ""

// ErrStale is returned when a file changed since the version a write or
// remove expected.
var ErrStale = errors.New("claudetool: file changed since it was read")

// FileInfo describes a file as its FileBackend sees it.
type FileInfo struct {
	Path    string
	Size    int64
	Mode    fs.FileMode
	IsDir   bool
	Version Version
}

// FileBackend is how the file tools reach a conversation's files. Paths are
// the ones the model sees; errors name no other path. A missing path wraps
// fs.ErrNotExist; a read-only backend returns syscall.EROFS.
type FileBackend interface {
	Stat(ctx context.Context, path string) (FileInfo, error)
	ReadFile(ctx context.Context, path string) ([]byte, FileInfo, error)
	ReadDir(ctx context.Context, path string) ([]FileInfo, error)
	// WriteFile creates path's parents and writes it in one open-write-close.
	// If expect is not the file's current version it returns ErrStale and
	// leaves the file; if expect is NoVersion and the file exists it returns
	// an error wrapping fs.ErrExist.
	WriteFile(ctx context.Context, path string, data []byte, mode fs.FileMode, expect Version) (FileInfo, error)
	// Remove deletes path, or returns ErrStale if expect is not its version.
	Remove(ctx context.Context, path string, expect Version) error
}

func versionOf(data []byte) Version {
	sum := sha256.Sum256(data)
	return Version(hex.EncodeToString(sum[:]))
}

type hostFileBackend struct {
	// mu makes the version check and the write one step against this process.
	mu sync.Mutex
}

// NewHostFileBackend returns the backend over this host's files.
func NewHostFileBackend() FileBackend { return &hostFileBackend{} }

func hostInfo(path string, info fs.FileInfo, data []byte) FileInfo {
	fi := FileInfo{Path: path, Size: info.Size(), Mode: info.Mode(), IsDir: info.IsDir()}
	if !info.IsDir() {
		fi.Version = versionOf(data)
	}
	return fi
}

func (*hostFileBackend) Stat(_ context.Context, path string) (FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return FileInfo{}, err
	}
	if info.IsDir() {
		return hostInfo(path, info, nil), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return FileInfo{}, err
	}
	return hostInfo(path, info, data), nil
}

func (*hostFileBackend) ReadFile(_ context.Context, path string) ([]byte, FileInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, FileInfo{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, FileInfo{}, err
	}
	return data, hostInfo(path, info, data), nil
}

func (b *hostFileBackend) ReadDir(ctx context.Context, path string) ([]FileInfo, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	infos := make([]FileInfo, 0, len(entries))
	for _, entry := range entries {
		fi, err := b.Stat(ctx, filepath.Join(path, entry.Name()))
		if err != nil {
			return nil, err
		}
		infos = append(infos, fi)
	}
	return infos, nil
}

// current is path's version, NoVersion if it does not exist.
func (*hostFileBackend) current(path string) (Version, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return NoVersion, nil
	}
	if err != nil {
		return NoVersion, err
	}
	return versionOf(data), nil
}

func (b *hostFileBackend) WriteFile(ctx context.Context, path string, data []byte, mode fs.FileMode, expect Version) (FileInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	current, err := b.current(path)
	if err != nil {
		return FileInfo{}, err
	}
	if current != expect {
		if expect == NoVersion {
			return FileInfo{}, &fs.PathError{Op: "create", Path: path, Err: fs.ErrExist}
		}
		return FileInfo{}, ErrStale
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return FileInfo{}, err
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		return FileInfo{}, err
	}
	return b.Stat(ctx, path)
}

func (b *hostFileBackend) Remove(_ context.Context, path string, expect Version) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	current, err := b.current(path)
	if err != nil {
		return err
	}
	if current != NoVersion && current != expect {
		return ErrStale
	}
	return os.Remove(path)
}

// defaultHostFiles is the backend of tools given none, shared so its writes
// to one file are serialized.
var defaultHostFiles = NewHostFileBackend()

// errStaleRetry is ErrStale as the tools tell the model.
var errStaleRetry = errors.New("file changed since it was read; reread and retry")

// filesOrHost is files, or this host's if a tool was given none.
func filesOrHost(files FileBackend) FileBackend {
	if files == nil {
		return defaultHostFiles
	}
	return files
}

// refusedFiles is the files of a conversation whose sandbox did not open:
// every access fails with err.
type refusedFiles struct{ err error }

func (r refusedFiles) Stat(context.Context, string) (FileInfo, error) { return FileInfo{}, r.err }
func (r refusedFiles) ReadFile(context.Context, string) ([]byte, FileInfo, error) {
	return nil, FileInfo{}, r.err
}
func (r refusedFiles) ReadDir(context.Context, string) ([]FileInfo, error) { return nil, r.err }
func (r refusedFiles) WriteFile(context.Context, string, []byte, fs.FileMode, Version) (FileInfo, error) {
	return FileInfo{}, r.err
}
func (r refusedFiles) Remove(context.Context, string, Version) error { return r.err }
