package yandexdisk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// StreamPartSize bounds memory used by one active archive upload. Parts
// remain compatible with existing version-1 manifests and downloads.
const StreamPartSize = 32 << 20

// UploadStream accepts an unknown-length archive. The producer must report
// its final error before the completion manifest is published.
func (c Client) UploadStream(ctx context.Context, remote string, produce func(io.Writer) error) (Manifest, string, error) {
	if err := acquireUpload(ctx); err != nil {
		return Manifest{}, "", err
	}
	defer releaseUpload()
	return c.uploadStream(ctx, remote, StreamPartSize, produce)
}

func (c Client) uploadStream(ctx context.Context, remote string, partSize int, produce func(io.Writer) error) (Manifest, string, error) {
	m := Manifest{Version: 1}
	if partSize <= 0 || int64(partSize) > PartSize {
		return m, "", errors.New("invalid stream part size")
	}
	if err := c.Check(ctx, remote); err != nil {
		return m, "", err
	}
	hash := sha256.New()
	buf := make([]byte, 0, partSize)
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Keep the manifest within the existing 4 MiB read limit.
		if len(m.Parts) >= 24000 {
			return errors.New("stream exceeds maximum part count")
		}
		sum := sha256.Sum256(buf)
		part := Part{Name: fmt.Sprintf("archive.part%06d", len(m.Parts)+1), Size: int64(len(buf)), SHA256: hex.EncodeToString(sum[:])}
		var err error
		for attempt := 0; attempt < 3; attempt++ {
			if err = c.upload(ctx, remote+"/"+part.Name, part.Size, bytes.NewReader(buf)); err == nil {
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		if err != nil {
			return err
		}
		_, _ = hash.Write(buf)
		m.Parts = append(m.Parts, part)
		m.Size += part.Size
		buf = buf[:0]
		return nil
	}
	var writeErr error
	writer := streamWriter(func(p []byte) (int, error) {
		if writeErr != nil {
			return 0, writeErr
		}
		consumed := 0
		for len(p) > 0 {
			if err := ctx.Err(); err != nil {
				writeErr = err
				return consumed, err
			}
			n := min(len(p), partSize-len(buf))
			buf = append(buf, p[:n]...)
			p = p[n:]
			consumed += n
			if len(buf) == partSize {
				if err := flush(); err != nil {
					writeErr = err
					return consumed, err
				}
			}
		}
		return consumed, nil
	})
	produceErr := produce(writer)
	if writeErr != nil {
		return m, "", writeErr
	}
	if produceErr != nil {
		return m, "", produceErr
	}
	if err := flush(); err != nil {
		return m, "", err
	}
	if m.Size == 0 {
		return m, "", errors.New("empty backup stream")
	}
	if err := c.putJSON(ctx, remote+"/manifest.json", m); err != nil {
		return m, "", err
	}
	return m, hex.EncodeToString(hash.Sum(nil)), nil
}

type streamWriter func([]byte) (int, error)

func (w streamWriter) Write(p []byte) (int, error) { return w(p) }
