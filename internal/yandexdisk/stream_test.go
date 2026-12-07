package yandexdisk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"testing"
)

func TestUploadStreamRoundTrip(t *testing.T) {
	d := &fakeDisk{files: map[string][]byte{}, dirs: map[string]bool{}}
	c := Client{Token: "test-token", HTTP: &http.Client{Transport: d}}
	ctx := context.Background()
	remote := "disk:/backup/server/stream"
	data := []byte("abcdefghijk")
	m, hash, err := c.uploadStream(ctx, remote, 4, func(w io.Writer) error {
		if _, err := w.Write(data[:3]); err != nil {
			return err
		}
		_, err := w.Write(data[3:])
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(data)
	if hash != hex.EncodeToString(want[:]) || m.Size != int64(len(data)) || len(m.Parts) != 3 || m.Parts[2].Size != 3 {
		t.Fatalf("bad manifest: %+v %s", m, hash)
	}
	var restored bytes.Buffer
	if err := c.DownloadArchiveTo(ctx, remote, &restored); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored.Bytes(), data) {
		t.Fatal("data mismatch")
	}
}

func TestUploadStreamProducerFailureDoesNotPublish(t *testing.T) {
	for _, failUpload := range []bool{false, true} {
		d := &fakeDisk{files: map[string][]byte{}, dirs: map[string]bool{}, fail: failUpload}
		c := Client{Token: "test-token", HTTP: &http.Client{Transport: d}}
		remote := "disk:/backup/server/failed"
		_, _, err := c.uploadStream(context.Background(), remote, 4, func(w io.Writer) error {
			if _, err := w.Write([]byte("abcd")); err != nil {
				return err
			}
			return errors.New("producer failed after writing data")
		})
		if err == nil {
			t.Fatal("accepted failed upload")
		}
		if _, ok := d.files[remote+"/manifest.json"]; ok {
			t.Fatal("published incomplete archive")
		}
	}
}

func TestUploadStreamEmptyAndCancelled(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		d := &fakeDisk{files: map[string][]byte{}, dirs: map[string]bool{}}
		c := Client{Token: "test-token", HTTP: &http.Client{Transport: d}}
		ctx, cancel := context.WithCancel(context.Background())
		remote := "disk:/backup/server/empty"
		_, _, err := c.uploadStream(ctx, remote, 4, func(w io.Writer) error {
			if cancelled {
				cancel()
				_, err := w.Write([]byte("data"))
				return err
			}
			return nil
		})
		cancel()
		if err == nil {
			t.Fatal("accepted empty or cancelled stream")
		}
		if _, ok := d.files[remote+"/manifest.json"]; ok {
			t.Fatal("published invalid archive")
		}
	}
}


func TestUploadStreamSerializesTransfersAndHonorsCancellation(t *testing.T) {
	d := &fakeDisk{files: map[string][]byte{}, dirs: map[string]bool{}}
	c := Client{Token: "test-token", HTTP: &http.Client{Transport: d}}
	started := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)

	go func() {
		_, _, err := c.UploadStream(context.Background(), "disk:/backup/server/first", func(w io.Writer) error {
			close(started)
			<-release
			_, err := io.WriteString(w, "first archive")
			return err
		})
		firstDone <- err
	}()

	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	secondStarted := false
	_, _, err := c.UploadStream(ctx, "disk:/backup/server/second", func(w io.Writer) error {
		secondStarted = true
		_, err := io.WriteString(w, "second archive")
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled wait for upload gate, got %v", err)
	}
	if secondStarted {
		t.Fatal("second producer started while the first upload held the gate")
	}

	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}
