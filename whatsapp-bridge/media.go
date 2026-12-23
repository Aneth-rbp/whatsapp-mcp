package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const (
	mediaDir = "store/media"
	// Chats whose files are saved on arrival: one JID per line, '#' starts a comment.
	mediaChatsFile       = "store/media-chats.txt"
	mediaRetention       = 15 * 24 * time.Hour
	mediaPurgeInterval   = time.Hour
	mediaDownloadTimeout = 2 * time.Minute
	maxMediaBytes        = 25 << 20
)

// Reasons a file cannot be delivered, returned by /api/download.
const (
	reasonNotFound    = "not_found"
	reasonUnsupported = "unsupported"
	reasonTooLarge    = "too_large"
	reasonExpired     = "expired"
	reasonFailed      = "failed"
)

var (
	documentExtensions = map[string]bool{".pdf": true, ".docx": true, ".html": true, ".htm": true}
	documentMimetypes  = map[string]string{
		"application/pdf":    ".pdf",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document": ".docx",
		"text/html": ".html",
	}
	arrivalRetryDelays = []time.Duration{5 * time.Second, 30 * time.Second}
	arrivalSlots       = make(chan struct{}, 2)
)

type mediaError struct {
	Reason  string
	Message string
}

func (e *mediaError) Error() string { return e.Message }

type mediaFetcher interface {
	Download(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error)
}

type mediaFile struct {
	MediaType string
	Filename  string
	Path      string
}

// documentFilename adds the extension of the declared type when the sender's name has none.
func documentFilename(name, mimetype string) string {
	if filepath.Ext(name) != "" {
		return name
	}
	return name + documentMimetypes[strings.TrimSpace(strings.SplitN(mimetype, ";", 2)[0])]
}

// mediaExtension returns "" for files that are never downloaded.
func mediaExtension(mediaType, filename string) string {
	switch mediaType {
	case "image":
		return ".jpg"
	case "audio":
		return ".ogg"
	case "document":
		if ext := strings.ToLower(filepath.Ext(filename)); documentExtensions[ext] {
			return ext
		}
	}
	return ""
}

// mediaPath never uses the sender's file name: it could escape the folder or collide.
func mediaPath(chatJID, messageID, extension string) string {
	sum := sha256.Sum256([]byte(chatJID + "\x00" + messageID))
	return filepath.Join(mediaDir, hex.EncodeToString(sum[:])+extension)
}

func isMediaChat(chatJID string) bool {
	content, err := os.ReadFile(mediaChatsFile)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(content), "\n") {
		if strings.TrimSpace(strings.SplitN(line, "#", 2)[0]) == chatJID {
			return true
		}
	}
	return false
}

func isViewOnce(msg *events.Message) bool {
	return msg.IsViewOnce || msg.IsViewOnceV2 || msg.IsViewOnceV2Extension
}

// downloadMedia returns the stored file of a message, downloading it first if needed.
func downloadMedia(ctx context.Context, fetcher mediaFetcher, messageStore *MessageStore, messageID, chatJID string) (mediaFile, error) {
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err := messageStore.GetMediaInfo(messageID, chatJID)
	if err != nil {
		return mediaFile{}, &mediaError{reasonNotFound, "message not found"}
	}

	extension := mediaExtension(mediaType, filename)
	if extension == "" {
		return mediaFile{}, &mediaError{reasonUnsupported, "file type not supported"}
	}
	path, err := filepath.Abs(mediaPath(chatJID, messageID, extension))
	if err != nil {
		return mediaFile{}, &mediaError{reasonFailed, "could not resolve the storage path"}
	}
	file := mediaFile{MediaType: mediaType, Filename: filename, Path: path}
	if _, err := os.Stat(path); err == nil {
		return file, nil
	}

	if fileLength > maxMediaBytes {
		return mediaFile{}, tooLargeError()
	}
	if url == "" || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return mediaFile{}, &mediaError{reasonFailed, "incomplete media information for download"}
	}

	ctx, cancel := context.WithTimeout(ctx, mediaDownloadTimeout)
	defer cancel()
	data, err := fetcher.Download(ctx, &MediaDownloader{
		URL:           url,
		DirectPath:    extractDirectPathFromURL(url),
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType(mediaType),
	})
	if err != nil {
		return mediaFile{}, downloadError(err)
	}
	if len(data) > maxMediaBytes {
		return mediaFile{}, tooLargeError()
	}
	if err := writeMedia(path, data); err != nil {
		return mediaFile{}, &mediaError{reasonFailed, "could not save the file"}
	}
	return file, nil
}

func waMediaType(mediaType string) whatsmeow.MediaType {
	switch mediaType {
	case "image":
		return whatsmeow.MediaImage
	case "audio":
		return whatsmeow.MediaAudio
	default:
		return whatsmeow.MediaDocument
	}
}

func tooLargeError() error {
	return &mediaError{reasonTooLarge, fmt.Sprintf("file is larger than %d MB", maxMediaBytes>>20)}
}

func downloadError(err error) error {
	if errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) {
		return &mediaError{reasonExpired, "WhatsApp no longer serves this file"}
	}
	return &mediaError{reasonFailed, "download failed"}
}

func writeMedia(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// saveMediaOnArrival downloads in the background, before WhatsApp expires the link.
func saveMediaOnArrival(fetcher mediaFetcher, messageStore *MessageStore, messageID, chatJID, mediaType, filename string, logger waLog.Logger) {
	if mediaExtension(mediaType, filename) == "" || !isMediaChat(chatJID) {
		return
	}
	go func() {
		arrivalSlots <- struct{}{}
		defer func() { <-arrivalSlots }()
		if err := downloadWithRetries(fetcher, messageStore, messageID, chatJID); err != nil {
			logger.Warnf("Failed to save %s on arrival: %v", mediaType, err)
		}
	}()
}

func downloadWithRetries(fetcher mediaFetcher, messageStore *MessageStore, messageID, chatJID string) error {
	for attempt := 0; ; attempt++ {
		_, err := downloadMedia(context.Background(), fetcher, messageStore, messageID, chatJID)
		var failure *mediaError
		retryable := errors.As(err, &failure) && failure.Reason == reasonFailed
		if !retryable || attempt == len(arrivalRetryDelays) {
			return err
		}
		time.Sleep(arrivalRetryDelays[attempt])
	}
}

func purgeOldMedia(now time.Time) (int, error) {
	entries, err := os.ReadDir(mediaDir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || info.IsDir() || now.Sub(info.ModTime()) < mediaRetention {
			continue
		}
		if err := os.Remove(filepath.Join(mediaDir, entry.Name())); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

func purgeMediaPeriodically(logger waLog.Logger) {
	for {
		removed, err := purgeOldMedia(time.Now())
		if err != nil {
			logger.Warnf("Failed to purge old media: %v", err)
		} else if removed > 0 {
			logger.Infof("Purged %d old media files", removed)
		}
		time.Sleep(mediaPurgeInterval)
	}
}
