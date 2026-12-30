package whatsapp

import (
	"errors"
	"io"
	"os"

	"go.mau.fi/whatsmeow"
)

// StorageError is a failure of the server's own temporary storage: the
// directory is missing or read-only, or the disk is full. Answered with 500.
//
// Error leaves the cause out because it ends up in API responses and names
// server paths; ServiceError logs Err. It deliberately has no Unwrap:
// syscall.Errno satisfies net.Error, so whatsmeow would take a full disk for a
// network failure and keep retrying the download.
type StorageError struct {
	Err error
}

func (e *StorageError) Error() string {
	return "the server could not use its temporary storage"
}

// storageErr wraps a file error, leaving nil and io.EOF as they are.
func storageErr(err error) error {
	if err == nil || errors.Is(err, io.EOF) {
		return err
	}
	return &StorageError{Err: err}
}

// TempFile is a temp file that leaves nothing behind if the process dies: it is
// unlinked as soon as it is created, and the descriptor keeps it alive until
// Close. Its errors are *StorageError. It implements whatsmeow.File.
//
// It doesn't expose the *os.File, so io.Copy can't bypass its Write.
type TempFile struct {
	f *os.File
	// linked is set where an open file can't be unlinked (Windows).
	linked bool
	// limit, when positive, fails writes that would grow the file past it with
	// ErrTooLarge, so an oversized download stops early instead of filling the
	// disk.
	limit int64
	off   int64
	// truncated records a Truncate call: see downloadFromHosts.
	truncated bool
}

var _ whatsmeow.File = (*TempFile)(nil)

// NewTempFile creates a TempFile named after pattern (see os.CreateTemp).
func NewTempFile(pattern string) (*TempFile, error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return nil, storageErr(err)
	}
	return &TempFile{f: f, linked: os.Remove(f.Name()) != nil}, nil
}

func (t *TempFile) Close() error {
	err := t.f.Close()
	if t.linked {
		_ = os.Remove(t.f.Name())
	}
	return storageErr(err)
}

func (t *TempFile) Read(p []byte) (int, error) {
	n, err := t.f.Read(p)
	t.off += int64(n)
	return n, storageErr(err)
}

func (t *TempFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := t.f.ReadAt(p, off)
	return n, storageErr(err)
}

func (t *TempFile) Write(p []byte) (int, error) {
	if t.limit > 0 && t.off+int64(len(p)) > t.limit {
		return 0, ErrTooLarge
	}
	n, err := t.f.Write(p)
	t.off += int64(n)
	return n, storageErr(err)
}

func (t *TempFile) WriteAt(p []byte, off int64) (int, error) {
	if t.limit > 0 && off+int64(len(p)) > t.limit {
		return 0, ErrTooLarge
	}
	n, err := t.f.WriteAt(p, off)
	return n, storageErr(err)
}

func (t *TempFile) Seek(offset int64, whence int) (int64, error) {
	pos, err := t.f.Seek(offset, whence)
	if err == nil {
		t.off = pos
	}
	return pos, storageErr(err)
}

func (t *TempFile) Truncate(size int64) error {
	t.truncated = true
	return storageErr(t.f.Truncate(size))
}

func (t *TempFile) Stat() (os.FileInfo, error) {
	st, err := t.f.Stat()
	return st, storageErr(err)
}

// reset empties the file for a new attempt.
func (t *TempFile) reset() error {
	if err := t.Truncate(0); err != nil {
		return err
	}
	t.truncated = false
	_, err := t.Seek(0, io.SeekStart)
	return err
}
