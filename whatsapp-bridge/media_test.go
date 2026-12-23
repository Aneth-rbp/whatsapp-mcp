package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const testChat = "120000000001@g.us"

type fakeFetcher struct {
	data  []byte
	errs  []error
	calls atomic.Int32
}

func (f *fakeFetcher) Download(context.Context, whatsmeow.DownloadableMessage) ([]byte, error) {
	call := int(f.calls.Add(1))
	if len(f.errs) >= call && f.errs[call-1] != nil {
		return nil, f.errs[call-1]
	}
	return f.data, nil
}

func newTestStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Chdir(t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.StoreChat(testChat, "Test", time.Now()); err != nil {
		t.Fatal(err)
	}
	return store
}

func addMedia(t *testing.T, store *MessageStore, id, mediaType, filename string, length uint64) {
	t.Helper()
	err := store.StoreMessage(id, testChat, "1", "", time.Now(), false, mediaType, filename,
		"https://mmg.whatsapp.net/v/file.enc?x=1", []byte("k"), []byte("s"), []byte("e"), length)
	if err != nil {
		t.Fatal(err)
	}
}

func reasonOf(err error) string {
	var failure *mediaError
	if errors.As(err, &failure) {
		return failure.Reason
	}
	return ""
}

func TestDownloadStoresOnceInsideMediaDir(t *testing.T) {
	store := newTestStore(t)
	addMedia(t, store, "A", "document", "../../../escape.pdf", 4)
	addMedia(t, store, "B", "document", "../../../escape.pdf", 4)
	fetcher := &fakeFetcher{data: []byte("data")}

	first, err := downloadMedia(context.Background(), fetcher, store, "A", testChat)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := filepath.Abs(mediaDir)
	if filepath.Dir(first.Path) != root || strings.Contains(first.Path, "120000000001") {
		t.Fatalf("unexpected path %s", first.Path)
	}
	if _, err := downloadMedia(context.Background(), fetcher, store, "A", testChat); err != nil || fetcher.calls.Load() != 1 {
		t.Fatalf("stored file was downloaded again: %v, %d calls", err, fetcher.calls.Load())
	}
	second, err := downloadMedia(context.Background(), fetcher, store, "B", testChat)
	if err != nil || second.Path == first.Path {
		t.Fatalf("same-named files share a path: %v", err)
	}
}

func TestDownloadRefusals(t *testing.T) {
	store := newTestStore(t)
	addMedia(t, store, "video", "video", "v.mp4", 4)
	addMedia(t, store, "zip", "document", "a.zip", 4)
	addMedia(t, store, "big", "document", "a.pdf", maxMediaBytes+1)
	addMedia(t, store, "old", "image", "i.jpg", 4)
	cases := map[string]string{"video": reasonUnsupported, "zip": reasonUnsupported, "big": reasonTooLarge,
		"old": reasonExpired, "missing": reasonNotFound}
	for id, want := range cases {
		fetcher := &fakeFetcher{errs: []error{whatsmeow.ErrMediaDownloadFailedWith403}}
		if _, err := downloadMedia(context.Background(), fetcher, store, id, testChat); reasonOf(err) != want {
			t.Errorf("%s: got %v, want %s", id, err, want)
		}
	}
}

func TestRetriesOnlyTransientFailures(t *testing.T) {
	arrivalRetryDelays = []time.Duration{0, 0}
	store := newTestStore(t)
	addMedia(t, store, "A", "image", "i.jpg", 4)
	expired := &fakeFetcher{errs: []error{whatsmeow.ErrMediaDownloadFailedWith410}}
	if err := downloadWithRetries(expired, store, "A", testChat); reasonOf(err) != reasonExpired || expired.calls.Load() != 1 {
		t.Fatalf("expired link retried: %v, %d calls", err, expired.calls.Load())
	}
	flaky := &fakeFetcher{data: []byte("data"), errs: []error{errors.New("reset"), errors.New("reset")}}
	if err := downloadWithRetries(flaky, store, "A", testChat); err != nil || flaky.calls.Load() != 3 {
		t.Fatalf("got %v after %d calls", err, flaky.calls.Load())
	}
}

func TestArrivalOnlySavesListedChats(t *testing.T) {
	store := newTestStore(t)
	addMedia(t, store, "A", "image", "i.jpg", 4)
	path := mediaPath(testChat, "A", ".jpg")
	fetcher := &fakeFetcher{data: []byte("data")}

	saveMediaOnArrival(fetcher, store, "A", testChat, "image", "i.jpg", waLog.Noop)
	os.WriteFile(mediaChatsFile, []byte("# groups\n999@g.us\n"), 0600)
	saveMediaOnArrival(fetcher, store, "A", testChat, "image", "i.jpg", waLog.Noop)
	time.Sleep(50 * time.Millisecond)
	if fetcher.calls.Load() != 0 {
		t.Fatal("saved a file from a chat that is not listed")
	}

	os.WriteFile(mediaChatsFile, []byte(testChat+"  # Test\r\n"), 0600)
	saveMediaOnArrival(fetcher, store, "A", testChat, "image", "i.jpg", waLog.Noop)
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("file was not saved")
}

func TestPurgeRemovesOnlyOldFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	now := time.Now()
	for name, age := range map[string]time.Duration{"old.jpg": mediaRetention + time.Hour, "new.jpg": mediaRetention - time.Hour} {
		path := filepath.Join(mediaDir, name)
		if err := writeMedia(path, []byte("x")); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(path, now.Add(-age), now.Add(-age))
	}
	removed, err := purgeOldMedia(now)
	if err != nil || removed != 1 {
		t.Fatalf("removed %d, %v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(mediaDir, "new.jpg")); err != nil {
		t.Fatal("recent file was removed")
	}
}

func TestDirectPathKeepsSignature(t *testing.T) {
	got := extractDirectPathFromURL("https://mmg.whatsapp.net/v/t62/file.enc?ccb=11-4&oh=sig&oe=69000000&mms3=true")
	if got != "/v/t62/file.enc?ccb=11-4&oh=sig&oe=69000000&mms3=true" {
		t.Error(got)
	}
}

func TestDocumentFilename(t *testing.T) {
	if got := documentFilename("Contrato", "application/pdf"); got != "Contrato.pdf" {
		t.Error(got)
	}
	if got := documentFilename("a.docx", "application/pdf"); got != "a.docx" {
		t.Error(got)
	}
}
