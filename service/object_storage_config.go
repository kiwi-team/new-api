package service

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/objectstorage"
	"github.com/google/uuid"
)

const legacyStorageID = "legacy-s3"

var ErrStorageKey = errors.New("Configure the same stable CRYPTO_SECRET on all nodes")
var ErrS3NotConfigured = objectstorage.ErrNotConfigured

type storageVersion struct {
	objectstorage.Config
	Sealed string `json:"sealed,omitempty"`
}

type storageTarget struct {
	Draft     *storageVersion `json:"draft,omitempty"`
	Published *storageVersion `json:"published,omitempty"`
}

type storageDocument struct {
	previous  string
	Revision  int64                    `json:"revision"`
	Schema    int                      `json:"schema"`
	Active    string                   `json:"active"`
	ManagedAt int64                    `json:"managed_at"`
	Targets   map[string]storageTarget `json:"targets"`
}

type StorageEdit struct {
	Revision         int64                `json:"revision"`
	Target           objectstorage.Config `json:"target"`
	CredentialAction string               `json:"credential_action"`
	Credentials      objectstorage.Secret `json:"credentials"`
}

type StorageAction struct {
	Revision int64  `json:"revision"`
	ID       string `json:"id"`
}

type storageBinding struct {
	config objectstorage.Config
	store  objectstorage.Store
}

type cachedStorage struct {
	version storageVersion
	binding storageBinding
}

var storageClients sync.Map // one entry per managed target

func storageKey(domain string) ([]byte, error) {
	master := os.Getenv("CRYPTO_SECRET")
	if master == "" {
		master = os.Getenv("SESSION_SECRET")
	}
	if master == "" {
		return nil, ErrStorageKey
	}
	mac := hmac.New(sha256.New, []byte(master))
	mac.Write([]byte("new-api/object-storage/v1/" + domain))
	return mac.Sum(nil), nil
}

func storageCipher() (cipher.AEAD, error) {
	key, err := storageKey("credentials")
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (v *storageVersion) seal(s objectstorage.Secret) error {
	aead, err := storageCipher()
	if err != nil {
		return err
	}
	data, err := common.Marshal(s)
	if err != nil {
		return err
	}
	ciphertext := aead.Seal(nil, nil, data, []byte(v.ID+"/"+v.Driver))
	v.Sealed = "v1." + base64.RawURLEncoding.EncodeToString(ciphertext)
	return nil
}

func (v storageVersion) open() (storageBinding, error) {
	if previous, ok := storageClients.Load(v.ID); ok && previous.(cachedStorage).version == v {
		return previous.(cachedStorage).binding, nil
	}
	var secret objectstorage.Secret
	if v.CredentialMode == "static" {
		aead, err := storageCipher()
		if err != nil {
			return storageBinding{}, err
		}
		encoded, ok := strings.CutPrefix(v.Sealed, "v1.")
		data, err := base64.RawURLEncoding.DecodeString(encoded)
		if !ok || err != nil {
			return storageBinding{}, ErrStorageKey
		}
		plaintext, err := aead.Open(nil, nil, data, []byte(v.ID+"/"+v.Driver))
		if err != nil || common.Unmarshal(plaintext, &secret) != nil {
			return storageBinding{}, ErrStorageKey
		}
	}
	binding, err := openStorage(v.Config, secret)
	if err == nil {
		storageClients.Store(v.ID, cachedStorage{v, binding})
	}
	return binding, err
}

func openStorage(c objectstorage.Config, s objectstorage.Secret) (storageBinding, error) {
	h := http.Client{}
	if existing := GetHttpClient(); existing != nil && !common.TLSInsecureSkipVerify {
		h = *existing
	}
	h.Jar = nil
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	st, err := objectstorage.New(c, s, &h)
	return storageBinding{c, st}, err
}

func legacyStorage() (objectstorage.Config, objectstorage.Secret, bool) {
	opts := model.LegacyStorageValues()
	for _, v := range opts {
		if v == "" {
			return objectstorage.Config{}, objectstorage.Secret{}, false
		}
	}
	return objectstorage.Config{ID: legacyStorageID, Name: "Legacy S3", Driver: objectstorage.S3, Region: opts["S3Region"], Bucket: opts["S3Bucket"], Delivery: "https://" + opts["S3Bucket"] + "." + opts["S3Endpoint"], CredentialMode: "static"}, objectstorage.Secret{AccessKey: opts["S3AK"], SecretKey: opts["S3SK"]}, true
}

func readStorage(ctx context.Context) (storageDocument, error) {
	row, err := model.ReadStorageOption(ctx)
	var doc storageDocument
	if err != nil {
		return doc, objectstorage.ErrUnavailable
	}
	if row.Key == "" {
		return storageDocument{Schema: 1, Targets: map[string]storageTarget{}}, nil
	}
	if common.UnmarshalJsonStr(row.Value, &doc) != nil || doc.Schema != 1 || doc.Targets == nil || doc.Revision <= 0 ||
		(doc.Active != "" && (doc.ManagedAt == 0 || doc.Targets[doc.Active].Published == nil)) {
		return doc, objectstorage.ErrUnavailable
	}
	for id, target := range doc.Targets {
		if id == "" || target.candidate() == nil || target.Published != nil && target.Published.ID != id || target.Draft != nil && target.Draft.ID != id {
			return doc, objectstorage.ErrUnavailable
		}
	}
	doc.previous = row.Value
	return doc, nil
}

func (d storageDocument) save(ctx context.Context) error {
	d.Revision++
	data, err := common.Marshal(d)
	if err != nil || len(data) > 60000 {
		return objectstorage.ErrInvalid
	}
	return model.ReplaceStorageOption(ctx, d.previous, string(data))
}

func (d storageDocument) preserveLegacy() error {
	if d.ManagedAt != 0 || d.Targets[legacyStorageID].Published != nil {
		return nil
	}
	c, s, ok := legacyStorage()
	if !ok {
		return nil
	}
	v := storageVersion{Config: c}
	if err := v.seal(s); err != nil {
		return err
	}
	d.Targets[legacyStorageID] = storageTarget{Published: &v}
	return nil
}

func activeStorage(ctx context.Context) (storageBinding, error) {
	d, err := readStorage(ctx)
	if err != nil {
		return storageBinding{}, err
	}
	if d.ManagedAt == 0 {
		c, s, ok := legacyStorage()
		if !ok {
			return storageBinding{}, objectstorage.ErrNotConfigured
		}
		return openStorage(c, s)
	}
	v := d.Targets[d.Active].Published
	if v == nil {
		return storageBinding{}, objectstorage.ErrNotConfigured
	}
	return v.open()
}

func CheckTaskVideoStorage(ctx context.Context) error {
	_, err := activeStorage(ctx)
	return err
}

func SaveStorageTarget(ctx context.Context, in StorageEdit) (string, error) {
	d, err := readStorage(ctx)
	if err != nil {
		return "", err
	}
	if d.Revision != in.Revision {
		return "", model.ErrStorageConflict
	}
	c := in.Target
	if err = c.Validate(); err != nil {
		return "", err
	}
	if c.ID == legacyStorageID {
		if err = d.preserveLegacy(); err != nil {
			return "", err
		}
	}
	target, found := d.Targets[c.ID]
	if c.ID == "" {
		c.ID = uuid.NewString()
	} else if !found {
		return "", objectstorage.ErrInvalid
	}
	if old := target.Published; old != nil && (old.Driver != c.Driver || old.Region != c.Region || old.Bucket != c.Bucket || old.Prefix != c.Prefix) {
		return "", objectstorage.ErrInvalid
	}
	old := target.Draft
	if old == nil {
		old = target.Published
	}
	v := storageVersion{Config: c}
	switch in.CredentialAction {
	case "keep":
		if old != nil && old.Driver == c.Driver && c.CredentialMode == "static" {
			v.Sealed = old.Sealed
		}
	case "clear":
		if c.CredentialMode != "role" {
			return "", objectstorage.ErrInvalid
		}
	case "replace":
		if c.CredentialMode != "static" || in.Credentials.AccessKey == "" || in.Credentials.SecretKey == "" {
			return "", objectstorage.ErrInvalid
		}
		if err = v.seal(in.Credentials); err != nil {
			return "", err
		}
	default:
		return "", objectstorage.ErrInvalid
	}
	if c.CredentialMode == "static" && v.Sealed == "" {
		return "", objectstorage.ErrInvalid
	}
	if in.CredentialAction != "replace" && in.Credentials != (objectstorage.Secret{}) {
		return "", objectstorage.ErrInvalid
	}
	if c.Delivery == "" {
		if _, err = storageKey("media"); err != nil {
			return "", err
		}
	}
	target.Draft = &v
	d.Targets[c.ID] = target
	return c.ID, d.save(ctx)
}

func (t storageTarget) candidate() *storageVersion {
	if t.Draft != nil {
		return t.Draft
	}
	return t.Published
}

func ChangeStorage(ctx context.Context, action string, in StorageAction) error {
	d, err := readStorage(ctx)
	if err != nil {
		return err
	}
	if d.Revision != in.Revision {
		return model.ErrStorageConflict
	}
	if in.ID == legacyStorageID {
		if action == "test" && d.ManagedAt == 0 && d.Targets[in.ID].candidate() == nil {
			c, secret, ok := legacyStorage()
			if !ok {
				return objectstorage.ErrNotConfigured
			}
			binding, err := openStorage(c, secret)
			if err != nil {
				return err
			}
			return binding.probe(ctx)
		}
		if err = d.preserveLegacy(); err != nil {
			return err
		}
	}
	t := d.Targets[in.ID]
	v := t.candidate()
	if action != "disable" && v == nil {
		return objectstorage.ErrInvalid
	}
	switch action {
	case "test", "activate":
		binding, err := v.open()
		if err != nil {
			return err
		}
		if err := binding.probe(ctx); err != nil {
			return err
		}
		if action == "test" {
			return nil
		}
	case "disable":
		if in.ID != "" {
			return objectstorage.ErrInvalid
		}
	default:
		return objectstorage.ErrInvalid
	}
	if d.ManagedAt == 0 {
		if err = d.preserveLegacy(); err != nil {
			return err
		}
		d.ManagedAt = time.Now().Unix()
	}
	if action == "disable" {
		d.Active = ""
	} else {
		t.Published = v
		t.Draft = nil
		d.Targets[in.ID] = t
		d.Active = in.ID
	}
	return d.save(ctx)
}

type StorageVersionView struct {
	objectstorage.Config
	Configured bool `json:"configured"`
}

func (v *storageVersion) view() *StorageVersionView {
	if v == nil {
		return nil
	}
	return &StorageVersionView{v.Config, v.Sealed != ""}
}

type StorageTargetView struct {
	ID        string              `json:"id"`
	Draft     *StorageVersionView `json:"draft"`
	Published *StorageVersionView `json:"published"`
}

type StorageView struct {
	Revision int64                  `json:"revision"`
	Active   string                 `json:"active"`
	Targets  []StorageTargetView    `json:"targets"`
	Drivers  []objectstorage.Driver `json:"drivers"`
}

func GetStorageView(ctx context.Context) (StorageView, error) {
	d, err := readStorage(ctx)
	if err != nil {
		return StorageView{}, err
	}
	view := StorageView{Revision: d.Revision, Active: d.Active, Targets: []StorageTargetView{}, Drivers: objectstorage.Drivers()}
	if d.ManagedAt == 0 {
		if c, _, ok := legacyStorage(); ok {
			view.Active = c.ID
			if d.Targets[c.ID].Published == nil {
				view.Targets = append(view.Targets, StorageTargetView{ID: c.ID, Published: &StorageVersionView{c, true}})
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(d.Targets)) {
		t := d.Targets[id]
		view.Targets = append(view.Targets, StorageTargetView{id, t.Draft.view(), t.Published.view()})
	}
	return view, nil
}

func (b storageBinding) key(relative string) string {
	if b.config.Prefix != "" {
		return b.config.Prefix + "/" + relative
	}
	return relative
}

func (b storageBinding) put(ctx context.Context, key string, r io.Reader, size int64, typ string, expires int64) (string, error) {
	full := b.key(key)
	link, err := storageURL(b.config, full, expires)
	if err != nil {
		return "", err
	}
	started := time.Now()
	if err = b.store.Put(ctx, full, r, size, typ); err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("Object storage upload failed: target=%s error=%s elapsed=%s", b.config.ID, err, time.Since(started)))
		return "", err
	}
	return link, nil
}
