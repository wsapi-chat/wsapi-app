package whatsapp

import (
	"bytes"
	"context"
	"io"

	"go.mau.fi/whatsmeow"
)

// mediaUploader is the part of *whatsmeow.Client used to upload media.
type mediaUploader interface {
	UploadReader(ctx context.Context, plaintext io.Reader, tempFile io.ReadWriteSeeker, appInfo whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
}

// uploadMedia encrypts and uploads data through a temp file (UploadReader).
// whatsmeow's Upload does it in memory: it keeps the ciphertext and then a
// second copy with the MAC appended, two more file-sized buffers on top of the
// plaintext for the whole upload.
func uploadMedia(ctx context.Context, up mediaUploader, data []byte, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	return up.UploadReader(ctx, bytes.NewReader(data), nil, mediaType)
}
