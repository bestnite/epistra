package reader

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"mail/internal/files"
)

func TestPrefetchAllowedImagesRespectsCountBudget(t *testing.T) {
	fs, err := files.New(t.TempDir())
	if err != nil {
		t.Fatalf("files.New: %v", err)
	}
	var fetches atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		fetches.Add(1)
		header := make(http.Header)
		header.Set("Content-Type", "image/png")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(bytes.NewReader(testPNG)),
			Request:    req,
		}, nil
	})}
	svc := NewService(Config{
		URLValidator: func(string) (string, error) { return "img.example", nil },
		ImageFiles:   fs,
		ImageClient:  client,
	})
	images := make([]RemoteImage, 0, maxPrefetchImageCount+20)
	for i := 1; i <= maxPrefetchImageCount+20; i++ {
		images = append(images, RemoteImage{ID: i, URL: "https://img.example/" + string(rune('a'+i%20)) + ".png"})
	}
	lm := &loadedMessage{mailboxID: "mb1", messageID: "m1", providerID: "p1"}
	saved, err := svc.prefetchAllowedImages(context.Background(), lm, images)
	if err != nil {
		t.Fatalf("prefetchAllowedImages: %v", err)
	}
	if saved <= 0 {
		t.Fatal("no images saved")
	}
	if got := int(fetches.Load()); got > maxPrefetchImageCount {
		t.Fatalf("fetches = %d, want <= %d", got, maxPrefetchImageCount)
	}
	if saved > maxPrefetchImageBytes {
		t.Fatalf("saved bytes = %d, want <= %d", saved, maxPrefetchImageBytes)
	}
}
