package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	"github.com/wsapi-chat/wsapi-app/internal/event"
)

// mediaDownloader is an internal interface for downloading media.
// *whatsmeow.Client satisfies this interface.
type mediaDownloader interface {
	DownloadToFile(ctx context.Context, msg whatsmeow.DownloadableMessage, file whatsmeow.File) error
}

// defaultDownloadTimeout caps how long a single whatsmeow download may
// hold a concurrency slot. 2 minutes is generous for the 100 MB file cap and
// prevents a stuck peer from indefinitely starving other requests.
const defaultDownloadTimeout = 2 * time.Minute

// MediaService wraps the whatsmeow client for media download operations.
//
// slots, when non-nil, caps the number of concurrent in-flight Download calls
// across all instances sharing this channel. A nil channel means unlimited.
// downloadTimeout caps how long a single Download may hold a slot.
type MediaService struct {
	dl              mediaDownloader
	logger          *slog.Logger
	maxFileSize     int64
	slots           chan struct{}
	downloadTimeout time.Duration
	// slotWait caps how long DownloadByID waits for a slot (0 = MediaSlotWait).
	slotWait time.Duration
}

// MediaDownloadResult holds the result of a media download.
// The caller must call Close when done reading.
type MediaDownloadResult struct {
	// Body streams the decrypted media content from a temp file.
	Body io.ReadCloser
	// Size is the number of decrypted bytes.
	Size int64
	// Filename is the suggested filename.
	Filename string
	// MimeType is the media MIME type.
	MimeType string
}

// DownloadByID downloads and decrypts a media file using an encoded media ID.
// The returned result streams content from a temp file to keep memory bounded.
func (m *MediaService) DownloadByID(ctx context.Context, mediaID string) (*MediaDownloadResult, error) {
	mediaInfo, err := event.DecodeMediaID(mediaID)
	if err != nil {
		return nil, fmt.Errorf("failed to decode media ID: %v", err)
	}

	if m.maxFileSize > 0 && mediaInfo.FileLength > uint64(m.maxFileSize) {
		return nil, fmt.Errorf("%w: %d bytes exceeds limit of %d bytes",
			ErrTooLarge, mediaInfo.FileLength, m.maxFileSize)
	}

	downloadableMsg := buildDownloadableMessage(mediaInfo)
	if downloadableMsg == nil {
		return nil, fmt.Errorf("unsupported media type: %s", mediaInfo.MediaType)
	}

	if m.slots != nil {
		wait := m.slotWait
		if wait <= 0 {
			wait = MediaSlotWait
		}
		t := time.NewTimer(wait)
		select {
		case m.slots <- struct{}{}:
			t.Stop()
			defer func() { <-m.slots }()
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
			return nil, fmt.Errorf("%w: no media slot free after %s", ErrBusy, wait)
		}
	}

	timeout := m.downloadTimeout
	if timeout <= 0 {
		timeout = defaultDownloadTimeout
	}
	dlCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Download, verify and decrypt straight into a temp file: whatsmeow's
	// Download holds the encrypted file and the decrypted copy in memory.
	f, err := os.CreateTemp("", "wsapi-media-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp file: %v", err)
	}
	// Unlink immediately — the fd keeps the file alive until Close.
	_ = os.Remove(f.Name())

	// The pre-download check trusts FileLength from the client-provided media
	// ID, which could be spoofed. Cap what is written instead: the encrypted
	// file is the plaintext plus up to one AES block of padding and the MAC.
	var file whatsmeow.File = f
	if m.maxFileSize > 0 {
		file = &cappedFile{File: f, limit: m.maxFileSize + encryptionOverhead}
	}
	if err := m.dl.DownloadToFile(dlCtx, downloadableMsg, file); err != nil {
		_ = f.Close()
		if errors.Is(err, ErrTooLarge) {
			return nil, fmt.Errorf("%w: download exceeds limit of %d bytes", ErrTooLarge, m.maxFileSize)
		}
		return nil, fmt.Errorf("failed to download media: %v", err)
	}

	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("failed to stat temp file: %v", err)
	}
	size := st.Size()
	if m.maxFileSize > 0 && size > m.maxFileSize {
		_ = f.Close()
		return nil, fmt.Errorf("%w: downloaded %d bytes exceeds limit of %d bytes",
			ErrTooLarge, size, m.maxFileSize)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("failed to seek temp file: %v", err)
	}

	return &MediaDownloadResult{
		Body:     f,
		Size:     size,
		Filename: generateFilename(mediaInfo.MediaType, mediaInfo.MimeType, mediaInfo.FileName),
		MimeType: mediaInfo.MimeType,
	}, nil
}

// encryptionOverhead is the most an encrypted media file adds to the
// plaintext: one AES block of PKCS#7 padding plus the 10-byte MAC.
const encryptionOverhead = 16 + 10

// cappedFile fails writes that would grow the file past limit with
// ErrTooLarge, so an oversized download stops early instead of filling the
// disk. Only Write/WriteAt are overridden; ReadFrom is not promoted (File is
// an interface), so io.Copy into it goes through Write.
type cappedFile struct {
	whatsmeow.File
	limit int64
	off   int64
}

func (c *cappedFile) Write(p []byte) (int, error) {
	if c.off+int64(len(p)) > c.limit {
		return 0, ErrTooLarge
	}
	n, err := c.File.Write(p)
	c.off += int64(n)
	return n, err
}

func (c *cappedFile) WriteAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > c.limit {
		return 0, ErrTooLarge
	}
	return c.File.WriteAt(p, off)
}

func (c *cappedFile) Seek(offset int64, whence int) (int64, error) {
	pos, err := c.File.Seek(offset, whence)
	if err == nil {
		c.off = pos
	}
	return pos, err
}

func buildDownloadableMessage(info event.MediaDownloadInfo) whatsmeow.DownloadableMessage {
	switch info.MediaType {
	case "image":
		return &waE2E.ImageMessage{
			URL:           proto.String(info.URL),
			DirectPath:    proto.String(info.DirectPath),
			MediaKey:      info.MediaKey,
			Mimetype:      proto.String(info.MimeType),
			FileLength:    proto.Uint64(info.FileLength),
			FileSHA256:    info.FileSHA256,
			FileEncSHA256: info.FileEncSHA256,
		}
	case "video":
		return &waE2E.VideoMessage{
			URL:           proto.String(info.URL),
			DirectPath:    proto.String(info.DirectPath),
			MediaKey:      info.MediaKey,
			Mimetype:      proto.String(info.MimeType),
			FileLength:    proto.Uint64(info.FileLength),
			FileSHA256:    info.FileSHA256,
			FileEncSHA256: info.FileEncSHA256,
		}
	case "audio", "voice":
		return &waE2E.AudioMessage{
			URL:           proto.String(info.URL),
			DirectPath:    proto.String(info.DirectPath),
			MediaKey:      info.MediaKey,
			Mimetype:      proto.String(info.MimeType),
			FileLength:    proto.Uint64(info.FileLength),
			FileSHA256:    info.FileSHA256,
			FileEncSHA256: info.FileEncSHA256,
			PTT:           proto.Bool(info.MediaType == "voice"),
		}
	case "document":
		return &waE2E.DocumentMessage{
			URL:           proto.String(info.URL),
			DirectPath:    proto.String(info.DirectPath),
			MediaKey:      info.MediaKey,
			Mimetype:      proto.String(info.MimeType),
			FileLength:    proto.Uint64(info.FileLength),
			FileSHA256:    info.FileSHA256,
			FileEncSHA256: info.FileEncSHA256,
			FileName:      proto.String(info.FileName),
		}
	case "sticker":
		return &waE2E.StickerMessage{
			URL:           proto.String(info.URL),
			DirectPath:    proto.String(info.DirectPath),
			MediaKey:      info.MediaKey,
			Mimetype:      proto.String(info.MimeType),
			FileLength:    proto.Uint64(info.FileLength),
			FileSHA256:    info.FileSHA256,
			FileEncSHA256: info.FileEncSHA256,
		}
	default:
		return nil
	}
}

// generateFilename creates an appropriate filename based on media type and metadata.
func generateFilename(mediaType, mimeType, originalFileName string) string {
	if originalFileName != "" {
		return originalFileName
	}

	timestamp := time.Now().Format("20060102_150405")
	baseFilename := fmt.Sprintf("whatsapp_media_%s", timestamp)

	switch mediaType {
	case "image":
		if strings.Contains(mimeType, "jpeg") || strings.Contains(mimeType, "jpg") {
			return baseFilename + ".jpg"
		} else if strings.Contains(mimeType, "png") {
			return baseFilename + ".png"
		} else if strings.Contains(mimeType, "webp") {
			return baseFilename + ".webp"
		}
		return baseFilename + ".jpg"
	case "video":
		if strings.Contains(mimeType, "mp4") {
			return baseFilename + ".mp4"
		} else if strings.Contains(mimeType, "avi") {
			return baseFilename + ".avi"
		} else if strings.Contains(mimeType, "mov") {
			return baseFilename + ".mov"
		}
		return baseFilename + ".mp4"
	case "audio", "voice":
		if strings.Contains(mimeType, "ogg") {
			return baseFilename + ".ogg"
		} else if strings.Contains(mimeType, "mp3") {
			return baseFilename + ".mp3"
		} else if strings.Contains(mimeType, "wav") {
			return baseFilename + ".wav"
		}
		return baseFilename + ".ogg"
	case "document":
		if strings.Contains(mimeType, "pdf") {
			return baseFilename + ".pdf"
		} else if strings.Contains(mimeType, "zip") {
			return baseFilename + ".zip"
		} else if strings.Contains(mimeType, "excel") || strings.Contains(mimeType, "spreadsheet") {
			return baseFilename + ".xlsx"
		} else if strings.Contains(mimeType, "word") || strings.Contains(mimeType, "document") {
			return baseFilename + ".docx"
		}
		return baseFilename + ".bin"
	case "sticker":
		return baseFilename + ".webp"
	default:
		return baseFilename + ".bin"
	}
}
