package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/pkg/objectstorage"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/google/uuid"
)

const storageMediaPath = "/api/storage/media/"

func validStorageKey(key string) bool {
	return key != "" && len(key) <= 1024 && path.Clean(key) == key && !strings.HasPrefix(key, "/") && !strings.ContainsAny(key, "\\\r\n\x00") && key != "." && key != ".." && !strings.HasPrefix(key, "../")
}

func mediaSignature(id, key string, until int64) (string, error) {
	secret, err := storageKey("media")
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, secret)
	fmt.Fprintf(mac, "%s\n%s\n%d\n", id, key, until) // Preserve previously issued media signatures.
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func storageURL(c objectstorage.Config, key string, until int64) (string, error) {
	if !validStorageKey(key) {
		return "", objectstorage.ErrInvalid
	}
	if c.Delivery != "" {
		return url.JoinPath(c.Delivery, (&url.URL{Path: key}).EscapedPath())
	}
	common.OptionMapRWMutex.RLock()
	base := system_setting.ServerAddress
	common.OptionMapRWMutex.RUnlock()
	if !objectstorage.ValidBase(base) {
		return "", objectstorage.ErrInvalid
	}
	link, err := url.Parse(base)
	if err != nil {
		return "", objectstorage.ErrInvalid
	}
	link.Path = strings.TrimRight(link.Path, "/") + storageMediaPath + c.ID + "/" + key
	sig, err := mediaSignature(c.ID, key, until)
	if err != nil {
		return "", err
	}
	q := url.Values{"access_token": {sig}, "expires": {strconv.FormatInt(until, 10)}}
	link.RawQuery = q.Encode()
	return link.String(), nil
}

func singleStorageRange(raw string, size int64) (start, end int64, ok bool) {
	spec, ok := strings.CutPrefix(raw, "bytes=")
	if !ok || size <= 0 {
		return 0, 0, false
	}
	a, b, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, 0, false
	}
	number := func(s string) (int64, bool) {
		if s == "" || strings.Trim(s, "0123456789") != "" {
			return 0, false
		}
		v, e := strconv.ParseInt(s, 10, 64)
		return v, e == nil
	}
	if a == "" {
		n, ok := number(b)
		return size - min(n, size), size - 1, ok && n > 0
	}
	start, ok = number(a)
	if !ok || start >= size {
		return 0, 0, false
	}
	if b == "" {
		return start, size - 1, true
	}
	end, ok = number(b)
	return start, min(end, size-1), ok && end >= start
}

func ServeStorageMedia(w http.ResponseWriter, r *http.Request, id, key string) {
	w.Header().Set("Cache-Control", "private, no-store")
	query := r.URL.Query()
	if query.Has("probe") {
		w.WriteHeader(404)
		return
	}
	until, err := strconv.ParseInt(query.Get("expires"), 10, 64)
	if err != nil || until < 0 || until != 0 && until <= time.Now().Unix() || !validStorageKey(key) {
		w.WriteHeader(404)
		return
	}
	expected, err := mediaSignature(id, key, until)
	if err != nil || !hmac.Equal([]byte(expected), []byte(query.Get("access_token"))) {
		w.WriteHeader(404)
		return
	}
	doc, err := readStorage(r.Context())
	if err != nil {
		w.WriteHeader(503)
		return
	}
	target := doc.Targets[id]
	version := target.Published
	if version == nil || version.Prefix != "" && !strings.HasPrefix(key, version.Prefix+"/") {
		w.WriteHeader(404)
		return
	}
	b, err := version.open()
	var object objectstorage.Object
	if err == nil {
		object, err = b.store.Stat(r.Context(), key)
	}
	if err != nil {
		storageReadError(w, err)
		return
	}
	size := object.Size
	status := 200
	span := ""
	responseRange := ""
	if ranges := r.Header.Values("Range"); len(ranges) > 0 {
		start, end, valid := singleStorageRange(strings.Join(ranges, ","), size)
		if !valid {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			w.WriteHeader(416)
			return
		}
		span = fmt.Sprintf("bytes=%d-%d", start, end)
		responseRange = fmt.Sprintf("bytes %d-%d/%d", start, end, size)
		size = end - start + 1
		status = 206
	}
	if r.Method == http.MethodGet {
		object, err = b.store.Open(r.Context(), key, span)
		if err != nil {
			storageReadError(w, err)
			return
		}
		defer object.Body.Close()
		if object.Size != size || span != "" && object.Range != responseRange {
			storageReadError(w, objectstorage.ErrUnavailable)
			return
		}
	}
	header := w.Header()
	header.Set("Accept-Ranges", "bytes")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
	typ, _, _ := mime.ParseMediaType(object.Type)
	switch typ {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/avif", "video/mp4", "video/webm", "audio/wav", "audio/x-wav", "audio/mpeg", "audio/mp4", "audio/ogg", "audio/flac", "audio/aac", "audio/webm":
	default:
		typ = "application/octet-stream"
		header.Set("Content-Disposition", "attachment")
	}
	header.Set("Content-Type", typ)
	header.Set("Content-Length", strconv.FormatInt(size, 10))
	if object.ETag != "" {
		header.Set("ETag", object.ETag)
	}
	if responseRange != "" {
		header.Set("Content-Range", responseRange)
	}
	w.WriteHeader(status)
	if object.Body != nil {
		_, _ = io.CopyN(w, object.Body, size)
	}
}

func storageReadError(w http.ResponseWriter, err error) {
	if errors.Is(err, objectstorage.ErrNotFound) || errors.Is(err, objectstorage.ErrDenied) {
		w.WriteHeader(404)
		return
	}
	w.WriteHeader(503)
}

func (b storageBinding) probe(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	key := b.key(".new-api-probes/" + uuid.NewString())
	payload := []byte(uuid.NewString())
	if err := b.store.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "application/octet-stream"); err != nil {
		return ErrStorageProbeWrite
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := b.store.DeleteProbe(cleanup, key); err != nil {
			logger.LogWarn(cleanup, fmt.Sprintf("Object storage probe cleanup failed: target=%s", b.config.ID))
		}
	}()
	object, err := b.store.Open(ctx, key, "")
	if err != nil {
		return ErrStorageProbeRead
	}
	defer object.Body.Close()
	got, err := io.ReadAll(io.LimitReader(object.Body, int64(len(payload)+1)))
	if err != nil || !bytes.Equal(got, payload) {
		return ErrStorageProbeRead
	}
	return nil
}

var ErrStorageProbeWrite = errors.New("Object storage write test failed")
var ErrStorageProbeRead = errors.New("Object storage read test failed")
