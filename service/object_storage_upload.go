package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/objectstorage"
	"github.com/gabriel-vasile/mimetype"
)

func fetchStorageSource(ctx context.Context, source string) (*http.Response, error) {
	u, err := url.Parse(source)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Fragment != "" || ValidateSSRFProtectedFetchURL(source) != nil {
		return nil, errors.New("invalid media download URL")
	}
	protected := GetSSRFProtectedHTTPClient()
	if protected == nil {
		return nil, objectstorage.ErrUnavailable
	}
	client := *protected
	client.Jar = nil
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 || next.URL.User != nil || (u.Scheme == "https" && next.URL.Scheme != "https") || (u.Query().Has("key") && !strings.EqualFold(next.URL.Host, u.Host)) {
			return http.ErrUseLastResponse
		}
		next.Header.Del("Referer")
		return ValidateSSRFProtectedFetchURL(next.URL.String())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, errors.New("invalid media download URL")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("media download failed")
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, fmt.Errorf("media download returned HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

func storageLimit() int64 {
	limit := constant.MaxFileDownloadMB
	if limit <= 0 {
		limit = 64
	}
	return int64(limit) << 20
}

func ArchiveTaskVideo(ctx context.Context, task *model.Task, source string, maxBytes int64) (string, error) {
	if task == nil || task.TaskID == "" || !strings.HasPrefix(source, "https://") {
		return "", errors.New("invalid task video URL or task ID")
	}
	b, err := activeStorage(ctx)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	resp, err := fetchStorageSource(ctx, source)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.ContentLength > maxBytes {
		return "", errors.New("task video exceeds download limit")
	}
	body := bufio.NewReader(http.MaxBytesReader(nil, resp.Body, maxBytes))
	head, err := body.Peek(512)
	if err != nil && err != io.EOF {
		return "", errors.New("could not read task video")
	}
	if !mimetype.Detect(head).Is("video/mp4") {
		return "", errors.New("task video download did not contain an MP4")
	}
	key := fmt.Sprintf("videos/%x.mp4", sha256.Sum256([]byte(task.TaskID)))
	return b.put(ctx, key, body, resp.ContentLength, "video/mp4", 0)
}

// UploadMediaAttempts keeps the destination and key fixed across retries.
func UploadMediaAttempts(ctx context.Context, file string, attempts int) (string, error) {
	if attempts < 1 || attempts > 3 {
		return "", objectstorage.ErrInvalid
	}
	return uploadMedia(ctx, file, attempts, 0)
}

func UploadMediaOnce(ctx context.Context, file string) (string, error) {
	return uploadMedia(ctx, file, 1, 0)
}

func UploadMedia(ctx context.Context, file string) (string, error) {
	return uploadMedia(ctx, file, 3, 0)
}

func upstreamMediaExpiry() int64 { return time.Now().Add(time.Hour).Unix() }

func uploadMedia(ctx context.Context, file string, attempts int, expiry int64) (string, error) {
	b, err := activeStorage(ctx)
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("%d-%s", time.Now().UnixNano(), common.GetRandomString(10))
	return b.uploadMedia(ctx, file, attempts, expiry, name)
}

func (b storageBinding) uploadMedia(ctx context.Context, file string, attempts int, expiry int64, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var err error
	limit := storageLimit()
	if !strings.HasPrefix(file, "https://") && !strings.HasPrefix(file, "http://") {
		if strings.HasPrefix(file, "data:") {
			_, payload, ok := strings.Cut(file, ",")
			if !ok {
				return "", errors.New("invalid data URI")
			}
			file = payload
		}
		if int64(base64.StdEncoding.DecodedLen(len(file))) > limit+2 {
			return "", errors.New("media exceeds upload limit")
		}
		data, err := base64.StdEncoding.DecodeString(file)
		if err != nil || int64(len(data)) > limit {
			return "", errors.New("invalid base64 media or upload size")
		}
		typ := mimetype.Detect(data)
		family, _, _ := strings.Cut(typ.String(), "/")
		key := family + "s/" + name + typ.Extension()
		for range attempts {
			link, e := b.put(ctx, key, bytes.NewReader(data), int64(len(data)), typ.String(), expiry)
			if e == nil {
				return link, nil
			}
			err = e
			if !errors.Is(err, objectstorage.ErrUnavailable) || ctx.Err() != nil {
				break
			}
		}
		return "", err
	}
	key := ""
	for range attempts {
		resp, e := fetchStorageSource(ctx, file)
		if e != nil {
			err = e
			if ctx.Err() != nil {
				break
			}
			continue
		}
		if resp.ContentLength > limit {
			resp.Body.Close()
			return "", errors.New("media exceeds upload limit")
		}
		r := bufio.NewReader(http.MaxBytesReader(nil, resp.Body, limit))
		head, e := r.Peek(512)
		if e != nil && e != io.EOF {
			resp.Body.Close()
			return "", errors.New("media download failed")
		}
		typ := mimetype.Detect(head)
		if key == "" {
			key = "images/" + name + typ.Extension()
		}
		link, e := b.put(ctx, key, r, resp.ContentLength, typ.String(), expiry)
		resp.Body.Close()
		if e == nil {
			return link, nil
		}
		err = e
		if !errors.Is(e, objectstorage.ErrUnavailable) || ctx.Err() != nil {
			break
		}
	}
	return "", err
}

func UploadMediaResponse(ctx context.Context, resp *http.Response) (string, error) {
	typ, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		typ = "application/octet-stream"
	}
	family, _, _ := strings.Cut(typ, "/")
	ext := ""
	if exts, _ := mime.ExtensionsByType(typ); len(exts) > 0 {
		ext = exts[0]
	}
	return uploadMediaStream(ctx, resp.Body, resp.ContentLength, typ, family+"s", ext, 0)
}

func uploadMediaStream(ctx context.Context, reader io.Reader, length int64, typ, folder, extension string, expiry int64) (string, error) {
	b, err := activeStorage(ctx)
	if err != nil {
		return "", err
	}
	if typ == "" {
		typ = "application/octet-stream"
	}
	extension = strings.ToLower(extension)
	if extension != "" && (!strings.HasPrefix(extension, ".") || strings.ContainsAny(extension, "/\\") || len(extension) > 32) {
		return "", errors.New("invalid media extension")
	}
	limit := storageLimit()
	if length > limit {
		return "", errors.New("media exceeds upload limit")
	}
	key := fmt.Sprintf("%s/%d-%s%s", folder, time.Now().UnixNano(), common.GetRandomString(10), extension)
	return b.put(ctx, key, http.MaxBytesReader(nil, io.NopCloser(reader), limit), length, typ, expiry)
}

func UploadAudio(ctx context.Context, r io.Reader, length int64, typ, ext string) (string, error) {
	return uploadMediaStream(ctx, r, length, typ, "audios", ext, 0)
}

func UploadUpstreamAudio(ctx context.Context, r io.Reader, length int64, typ, ext string) (string, error) {
	return uploadMediaStream(ctx, r, length, typ, "audios", ext, upstreamMediaExpiry())
}
