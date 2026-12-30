package whatsapp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"go.mau.fi/whatsmeow"
)

// errMediaHostUnreachable replaces the network error that whatsmeow loses after
// its last retry. whatsmeow logs the original one on every attempt.
var errMediaHostUnreachable = errors.New("the media server did not send the file")

// clientDownloader downloads media to a file with a whatsmeow client.
type clientDownloader struct {
	client *whatsmeow.Client
}

// DownloadToFile does what whatsmeow's method of the same name does, but walks
// the media hosts itself. whatsmeow's version moves on to the next host only in
// some cases, unlike its in-memory Download:
//
//   - After the last retry of a network failure it returns no error, so an
//     empty or partial file is checked and fails with ErrInvalidMediaHMAC,
//     which counts as final.
//   - It doesn't rewind the file between hosts, so what a host sent before
//     dropping the connection corrupts the copy from the next one.
func (d clientDownloader) DownloadToFile(ctx context.Context, msg whatsmeow.DownloadableMessage, file *TempFile) error {
	mediaType := whatsmeow.GetMediaType(msg)
	if mediaType == "" {
		return fmt.Errorf("%w %T", whatsmeow.ErrUnknownMediaType, msg)
	}
	path := msg.GetDirectPath()
	if path == "" {
		return whatsmeow.ErrNoURLPresent
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("media download path does not start with slash: %s", path)
	}
	encHash, hash, key := msg.GetFileEncSHA256(), msg.GetFileSHA256(), msg.GetMediaKey()
	if encHash == nil {
		key = nil // unencrypted media
	}
	if hash == nil {
		hash = make([]byte, 32) // matches nothing: a file without a hash is rejected
	}

	internals := d.client.DangerousInternals() //nolint:staticcheck // only way to download from one host at a time
	conn, err := internals.RefreshMediaConn(ctx, false)
	if err != nil {
		return fmt.Errorf("failed to refresh media connections: %w", err)
	}
	err = errors.New("no media hosts available")
	for _, host := range conn.Hosts {
		if rerr := file.reset(); rerr != nil {
			return rerr
		}
		url := fmt.Sprintf("https://%s%s&hash=%s&mms-type=%s&__wa-mms=",
			host.Hostname, path, base64.URLEncoding.EncodeToString(encHash), mmsTypes[mediaType])
		err = internals.DownloadAndDecryptToFile(ctx, url, key, mediaType, encHash, hash, file)
		// The MAC is cut off the end of the file once it has been received
		// whole. If that never happened, the HMAC failure isn't about the
		// file: every attempt on this host failed.
		if errors.Is(err, whatsmeow.ErrInvalidMediaHMAC) && !file.truncated {
			err = errMediaHostUnreachable
		}
		if err == nil || ctx.Err() != nil || isFinalDownloadError(err) {
			return err
		}
	}
	return fmt.Errorf("failed to download media from last host: %w", err)
}

// mmsTypes is the mms-type URL parameter for each media type that
// buildDownloadableMessage produces.
var mmsTypes = map[whatsmeow.MediaType]string{
	whatsmeow.MediaImage:    "image", // stickers too
	whatsmeow.MediaVideo:    "video",
	whatsmeow.MediaAudio:    "audio",
	whatsmeow.MediaDocument: "document",
}

// isFinalDownloadError reports whether another host can't change the outcome:
// the same errors as in whatsmeow, plus our own size and storage limits.
func isFinalDownloadError(err error) bool {
	var storage *StorageError
	return errors.Is(err, whatsmeow.ErrInvalidMediaSHA256) ||
		errors.Is(err, whatsmeow.ErrInvalidMediaEncSHA256) ||
		errors.Is(err, whatsmeow.ErrInvalidMediaHMAC) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) ||
		errors.Is(err, ErrTooLarge) ||
		errors.As(err, &storage)
}
