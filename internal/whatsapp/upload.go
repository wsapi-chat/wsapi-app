package whatsapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"go.mau.fi/whatsmeow"
)

// uploadStallTimeout is how long an upload to WhatsApp may go without sending a
// single byte, or waiting for the answer after the last one, before it is given
// up with ErrTimeout.
//
// It limits the lack of progress rather than the total time because no total
// fits: 100 MB take 14 minutes at 1 Mbps and that upload is healthy, while a
// hung one of 100 KB would keep its media slot just as long. A minute without
// progress is far beyond any pause of a working connection.
const uploadStallTimeout = time.Minute

// MediaUploadWindow is how much longer than usual the HTTP server keeps the
// connection of a media route writable, so the outcome of a slow upload still
// reaches the caller. It covers 100 MB at 1 Mbps. The message of an even slower
// upload is still sent, but the caller sees a dropped connection.
const MediaUploadWindow = 15 * time.Minute

// mediaUploader is the part of *whatsmeow.Client used to upload media.
type mediaUploader interface {
	UploadReader(ctx context.Context, plaintext io.Reader, tempFile io.ReadWriteSeeker, appInfo whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
}

// uploadMedia encrypts and uploads data through a temp file (UploadReader).
// whatsmeow's Upload does it in memory: it keeps the ciphertext and then a
// second copy with the MAC appended, two more file-sized buffers on top of the
// plaintext for the whole upload.
func uploadMedia(ctx context.Context, up mediaUploader, data []byte, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	return uploadMediaWithStall(ctx, up, data, mediaType, uploadStallTimeout)
}

var errUploadStalled = errors.New("upload stalled")

func uploadMediaWithStall(ctx context.Context, up mediaUploader, data []byte, mediaType whatsmeow.MediaType, stall time.Duration) (whatsmeow.UploadResponse, error) {
	// Our own file, because the one UploadReader creates stays on disk if the
	// process dies during the upload.
	f, err := NewTempFile("wsapi-upload-*")
	if err != nil {
		return whatsmeow.UploadResponse{}, err
	}
	defer func() { _ = f.Close() }()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(stall, func() { cancel(errUploadStalled) })
	defer timer.Stop()

	resp, err := up.UploadReader(ctx, bytes.NewReader(data), &progressFile{f: f, progress: func() { timer.Reset(stall) }}, mediaType)
	if err != nil && errors.Is(context.Cause(ctx), errUploadStalled) {
		return whatsmeow.UploadResponse{}, fmt.Errorf("%w: WhatsApp's media server stopped responding for %s during the upload; the message was not sent", ErrTimeout, stall)
	}
	return resp, err
}

// progressFile calls progress on every read and write. whatsmeow writes the
// encrypted file to it and then hands it to the HTTP client, which reads it as
// fast as the network takes it. It has no Close, so the HTTP client leaves
// closing the file to uploadMedia.
type progressFile struct {
	f        io.ReadWriteSeeker
	progress func()
}

func (p *progressFile) Read(b []byte) (int, error) {
	p.progress()
	return p.f.Read(b)
}

func (p *progressFile) Write(b []byte) (int, error) {
	p.progress()
	return p.f.Write(b)
}

func (p *progressFile) Seek(offset int64, whence int) (int64, error) {
	return p.f.Seek(offset, whence)
}
