package service

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/objectstorage"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestStorageDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(":memory:")
			case "mysql":
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN not set")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN not set")
				}
				driver = postgres.Open(dsn)
			}
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "storage_test_"}})
			require.NoError(t, err)
			sql, err := db.DB()
			require.NoError(t, err)
			if dialect == "sqlite" {
				sql.SetMaxOpenConns(1)
			}
			prior := model.DB
			model.DB = db
			oldTable := db.NamingStrategy.TableName("ObjectStorageConfig")
			t.Cleanup(func() {
				model.DB = prior
				require.NoError(t, db.Migrator().DropTable(oldTable, &model.Option{}))
				require.NoError(t, sql.Close())
			})
			require.NoError(t, db.AutoMigrate(&model.Option{}))
			require.NoError(t, model.MigrateStorageOption(db))
			require.False(t, db.Migrator().HasTable(oldTable))
			var version string
			query := "SELECT version()"
			if dialect == "sqlite" {
				query = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(query).Scan(&version).Error)
			t.Log(version)
			ctx := t.Context()
			var wg sync.WaitGroup
			results := make(chan error, 2)
			for _, value := range []string{"one", "two"} {
				wg.Go(func() { results <- model.ReplaceStorageOption(ctx, "", value) })
			}
			wg.Wait()
			close(results)
			success := 0
			for err := range results {
				if err == nil {
					success++
				} else {
					require.ErrorIs(t, err, model.ErrStorageConflict)
				}
			}
			assert.Equal(t, 1, success)
			row, err := model.ReadStorageOption(ctx)
			require.NoError(t, err)
			require.Contains(t, []string{"one", "two"}, row.Value)
			require.NoError(t, model.ReplaceStorageOption(ctx, row.Value, "next"))
			require.ErrorIs(t, model.ReplaceStorageOption(ctx, row.Value, "stale"), model.ErrStorageConflict)
			require.NoError(t, db.Delete(&row).Error)
			type oldConfig struct {
				ID       int `gorm:"primaryKey"`
				Revision int64
				Document string `gorm:"type:text"`
			}
			require.NoError(t, db.Table(oldTable).AutoMigrate(&oldConfig{}))
			require.NoError(t, db.Table(oldTable).Create(&oldConfig{1, 7, `{"schema":1,"active":"archive","managed_at":123,"targets":{"archive":{"published":{"id":"archive","bucket":"old","sealed":"v1.saved","version":"original"},"draft":{"id":"archive","name":"edited"}}}}`}).Error)
			require.NoError(t, model.MigrateStorageOption(db))
			doc, err := readStorage(ctx)
			require.NoError(t, err)
			assert.EqualValues(t, 7, doc.Revision)
			assert.Equal(t, "archive", doc.Active)
			require.NotNil(t, doc.Targets["archive"].Published)
			assert.Equal(t, "v1.saved", doc.Targets["archive"].Published.Sealed)
			require.NotNil(t, doc.Targets["archive"].Draft)
			assert.Equal(t, "edited", doc.Targets["archive"].Draft.Name)
			require.NoError(t, ChangeStorage(ctx, "disable", StorageAction{Revision: 7}))
			require.NoError(t, model.MigrateStorageOption(db))
			doc, err = readStorage(ctx)
			require.NoError(t, err)
			assert.EqualValues(t, 8, doc.Revision)
			assert.Empty(t, doc.Active)
		})
	}
}

func TestStorageSwitchAndDelivery(t *testing.T) {
	ctx := t.Context()
	t.Setenv("CRYPTO_SECRET", "dedicated-storage-integration-test-secret")
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sql, err := db.DB()
	require.NoError(t, err)
	sql.SetMaxOpenConns(1)
	priorDB := model.DB
	model.DB = db
	require.NoError(t, db.AutoMigrate(&model.Option{}))
	t.Cleanup(func() { model.DB = priorDB; require.NoError(t, sql.Close()) })
	options := common.OptionMap
	common.OptionMap = map[string]string{"S3Region": "us-east-1", "S3Bucket": "old-bucket", "S3Endpoint": "s3.amazonaws.com", "S3AK": "legacy-id", "S3SK": "legacy-secret"}
	t.Cleanup(func() { common.OptionMap = options })
	var fail atomic.Value
	fail.Store("")
	var probeWrites atomic.Int32
	probeReading := make(chan struct{}, 1)
	resumeRead := make(chan struct{})
	type stored struct{ body, typ string }
	data := map[string]stored{}
	var multipart stored
	var mu sync.Mutex
	const mp4 = "\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isommp42"
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if suffix, ok := strings.CutPrefix(r.URL.Path, storageMediaPath); ok {
			id, key, _ := strings.Cut(suffix, "/")
			ServeStorageMedia(w, r, id, key)
			return
		}
		if r.URL.Path == "/source" {
			assert.Empty(t, r.Header.Get("Authorization"))
			io.WriteString(w, mp4)
			return
		}
		if objectstorage.ProbeKey(r.URL.Path) {
			if r.Method == "PUT" {
				probeWrites.Add(1)
			}
			if r.Method == "GET" && fail.Load().(string) == "pause" {
				probeReading <- struct{}{}
				select {
				case <-resumeRead:
				case <-r.Context().Done():
					return
				}
			}
			if r.Method == fail.Load().(string) {
				w.WriteHeader(403)
				return
			}
			if r.Method == "GET" && fail.Load().(string) == "corrupt" {
				io.WriteString(w, "different")
				return
			}
		}
		key := r.Host + r.URL.Path
		mu.Lock()
		defer mu.Unlock()
		if r.Host == "old-bucket.s3.amazonaws.com" && r.Method == "GET" {
			assert.Empty(t, r.Header.Get("Authorization"))
			for name := range data {
				if strings.HasPrefix(name, "old-bucket.") && strings.HasSuffix(name, r.URL.Path) {
					key = name
					break
				}
			}
		} else {
			assert.NotEmpty(t, r.Header.Get("Authorization"))
		}
		switch r.Method {
		case "POST":
			switch {
			case r.URL.Query().Has("uploads"):
				multipart = stored{typ: r.Header.Get("Content-Type")}
				io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>fixture</UploadId></InitiateMultipartUploadResult>")
			case r.URL.Query().Get("uploadId") == "fixture":
				data[key] = multipart
				io.WriteString(w, "<CompleteMultipartUploadResult><ETag>fixture</ETag></CompleteMultipartUploadResult>")
			default:
				t.Errorf("unexpected multipart request: %s", r.URL.RawQuery)
			}
		case "PUT":
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			if r.URL.Query().Get("uploadId") == "fixture" {
				multipart.body += string(body)
			} else {
				data[key] = stored{string(body), r.Header.Get("Content-Type")}
			}
			w.Header().Set("ETag", `"fixture"`)
		case "DELETE":
			assert.True(t, objectstorage.ProbeKey(r.URL.Path))
			delete(data, key)
			w.WriteHeader(204)
		case "GET", "HEAD":
			v, ok := data[key]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", v.typ)
			w.Header().Set("ETag", `"fixture"`)
			http.ServeContent(w, r, "object", time.Time{}, strings.NewReader(v.body))
		default:
			t.Errorf("unexpected storage request %s", r.Method)
			w.WriteHeader(405)
		}
	}))
	defer fixture.Close()
	transport := fixture.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var dial net.Dialer
		return dial.DialContext(ctx, network, fixture.Listener.Addr().String())
	}
	defer transport.CloseIdleConnections()
	oldClient := httpClient
	httpClient = &http.Client{Transport: transport}
	setting := system_setting.GetFetchSetting()
	prevSetting, prevAddress := *setting, system_setting.ServerAddress
	setting.EnableSSRFProtection = false
	system_setting.ServerAddress = "https://media.example"
	t.Cleanup(func() { httpClient = oldClient; *setting = prevSetting; system_setting.ServerAddress = prevAddress })
	old, err := activeStorage(ctx)
	require.NoError(t, err)
	require.Equal(t, legacyStorageID, old.config.ID)
	task := model.Task{TaskID: "job"}
	edit := StorageEdit{Target: objectstorage.Config{Name: "OSS", Driver: objectstorage.OSS, Region: "cn-hangzhou", Bucket: "new-bucket", Prefix: "site", CredentialMode: "static"}, Credentials: objectstorage.Secret{AccessKey: "test-id", SecretKey: "a-secret-never-returned"}, CredentialAction: "replace"}
	id, err := SaveStorageTarget(ctx, edit)
	require.NoError(t, err)
	_, err = SaveStorageTarget(ctx, edit)
	require.ErrorIs(t, err, model.ErrStorageConflict)
	actual, err := activeStorage(ctx)
	require.NoError(t, err)
	assert.Equal(t, legacyStorageID, actual.config.ID)
	row, err := model.ReadStorageOption(ctx)
	require.NoError(t, err)
	assert.NotContains(t, row.Value, edit.Credentials.SecretKey)
	view, err := GetStorageView(ctx)
	require.NoError(t, err)
	encoded, err := common.Marshal(view)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "sealed")
	assert.NotContains(t, string(encoded), edit.Credentials.SecretKey)
	require.NoError(t, ChangeStorage(ctx, "test", StorageAction{1, id}))
	view, err = GetStorageView(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 1, view.Revision)
	assert.Equal(t, legacyStorageID, view.Active)
	for _, tc := range []struct {
		failure string
		want    error
	}{{"PUT", ErrStorageProbeWrite}, {"GET", ErrStorageProbeRead}, {"corrupt", ErrStorageProbeRead}} {
		fail.Store(tc.failure)
		require.ErrorIs(t, ChangeStorage(ctx, "activate", StorageAction{1, id}), tc.want)
		view, err = GetStorageView(ctx)
		require.NoError(t, err)
		assert.EqualValues(t, 1, view.Revision)
		assert.Equal(t, legacyStorageID, view.Active)
	}
	fail.Store("")
	writes := probeWrites.Load()
	require.NoError(t, ChangeStorage(ctx, "activate", StorageAction{1, id}))
	assert.Greater(t, probeWrites.Load(), writes)
	actual, err = activeStorage(ctx)
	require.NoError(t, err)
	assert.Equal(t, id, actual.config.ID)
	video, err := ArchiveTaskVideo(ctx, &task, "https://source.example/source", 1024)
	require.NoError(t, err)
	assert.Contains(t, video, "/"+id+"/site/videos/")
	link, err := UploadAudio(ctx, strings.NewReader("audio-content"), -1, "audio/mpeg", ".mp3")
	require.NoError(t, err)
	parsed, err := url.Parse(link)
	require.NoError(t, err)
	assert.Contains(t, parsed.Path, "/"+id+"/site/audios/")
	assert.Equal(t, "0", parsed.Query().Get("expires"))
	upstream, err := ResolveRemoteMediaRef(ctx, base64.StdEncoding.EncodeToString([]byte("input")))
	require.NoError(t, err)
	temp, err := url.Parse(upstream)
	require.NoError(t, err)
	expiry, err := strconv.ParseInt(temp.Query().Get("expires"), 10, 64)
	require.NoError(t, err)
	assert.Greater(t, expiry, time.Now().Unix())
	// Disable new writes and still read both stable and temporary links.
	require.NoError(t, ChangeStorage(ctx, "disable", StorageAction{Revision: 2}))
	_, err = activeStorage(ctx)
	require.ErrorIs(t, err, ErrS3NotConfigured)
	for _, tc := range []struct {
		method, span string
		status       int
		body         string
	}{{"GET", "", 200, "audio-content"}, {"HEAD", "", 200, ""}, {"GET", "bytes=2-4", 206, "dio"}, {"HEAD", "bytes=-3", 206, ""}, {"GET", "bytes=100-", 416, ""}, {"GET", "bytes=0-1,3-4", 416, ""}} {
		req, err := http.NewRequest(tc.method, link, nil)
		require.NoError(t, err)
		if tc.span != "" {
			req.Header.Set("Range", tc.span)
		}
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		assert.Equal(t, tc.status, resp.StatusCode)
		assert.Equal(t, tc.body, string(body))
		if tc.status == 416 {
			assert.Equal(t, "bytes */13", resp.Header.Get("Content-Range"))
		}
	}
	for _, invalid := range []string{strings.Replace(link, id, "another", 1), strings.Replace(link, "audios", "videos", 1), strings.Replace(link, "expires=0", "expires=1", 1)} {
		resp, err := httpClient.Get(invalid)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, 404, resp.StatusCode)
	}
	for name := range data {
		assert.False(t, objectstorage.ProbeKey(name))
	}
	// Read/write-only credentials can activate a channel. Probe cleanup is best effort.
	fail.Store("DELETE")
	require.NoError(t, ChangeStorage(ctx, "activate", StorageAction{3, legacyStorageID}))
	actual, err = activeStorage(ctx)
	require.NoError(t, err)
	assert.Equal(t, legacyStorageID, actual.config.ID)
	resp, err := httpClient.Get(link)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "audio-content", string(body))
	// An edit committed during the activation probe must win.
	fail.Store("pause")
	result := make(chan error, 1)
	go func() { result <- ChangeStorage(ctx, "activate", StorageAction{4, id}) }()
	select {
	case <-probeReading:
	case err := <-result:
		t.Fatalf("probe ended before reading: %v", err)
	}
	edit.Revision = 4
	edit.Target.ID = id
	edit.Target.Name = "Edited OSS"
	edit.CredentialAction = "keep"
	edit.Credentials = objectstorage.Secret{}
	_, err = SaveStorageTarget(ctx, edit)
	close(resumeRead)
	require.NoError(t, err)
	require.ErrorIs(t, <-result, model.ErrStorageConflict)
	view, err = GetStorageView(ctx)
	require.NoError(t, err)
	assert.Equal(t, legacyStorageID, view.Active)
	assert.EqualValues(t, 5, view.Revision)
	t.Run("managed S3 and OSS keep independent gateway links", func(t *testing.T) {
		fail.Store("")
		s3ID, err := SaveStorageTarget(ctx, StorageEdit{
			Revision: view.Revision,
			Target: objectstorage.Config{
				Name: "AWS archive", Driver: objectstorage.S3, Region: "cn-northwest-1",
				Bucket: "managed-s3-bucket", Prefix: "site", CredentialMode: "static",
			},
			CredentialAction: "replace",
			Credentials:      objectstorage.Secret{AccessKey: "managed-id", SecretKey: "managed-secret"},
		})
		require.NoError(t, err)
		require.NoError(t, ChangeStorage(ctx, "activate", StorageAction{view.Revision + 1, s3ID}))
		s3Link, err := UploadAudio(ctx, strings.NewReader("s3-audio"), 8, "audio/mpeg", ".mp3")
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(s3Link, "https://media.example"+storageMediaPath+s3ID+"/site/audios/"))

		require.NoError(t, ChangeStorage(ctx, "activate", StorageAction{view.Revision + 2, id}))
		for _, file := range []struct{ url, content string }{{s3Link, "s3-audio"}, {link, "audio-content"}} {
			resp, err := httpClient.Get(file.url)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, file.content, string(body))
		}
	})
	// A damaged managed document must never reactivate the plaintext S3 setup.
	require.NoError(t, db.Model(&model.Option{}).Where(&model.Option{Key: model.ObjectStorageOption}).Update("value", "{}").Error)
	_, err = activeStorage(ctx)
	require.ErrorIs(t, err, objectstorage.ErrUnavailable)
}
