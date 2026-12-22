package service

import (
	"errors"
	"net/http"
	"os"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/system_setting"
)

var reactorStorageHosts = []string{
	"reactor-files-uswe2-prod.s3-accelerate.amazonaws.com",
	"reactor-uploads-fpcx.s3.us-east-2.amazonaws.com",
	"reactor-uploads-qdph.s3.us-west-2.amazonaws.com",
	"s3.amazonaws.com",
	"storage.googleapis.com",
}

func reactorDevUploadProtection() (*common.SSRFProtection, bool, error) {
	protection, enabled, err := currentFetchProtection()
	if err == nil && enabled {
		protection.BenchmarkDNSHosts = reactorStorageHosts
	}
	return protection, enabled, err
}

// Keep development storage connections out of the general fetch connection pool.
var reactorDevUploadClient = sync.OnceValue(func() *http.Client {
	return newProtectedFetchHTTPClientWithDialer(nil, nil, reactorDevUploadProtection)
})

var ErrReactorStorageClient = errors.New("Reactor storage client unavailable")

// PutReactorStorage sends the reference image to a coordinator-issued HTTPS URL.
func PutReactorStorage(req *http.Request) (*http.Response, error) {
	target := req.URL
	if req.Method != http.MethodPut || target.Scheme != "https" || target.User != nil || target.Fragment != "" || target.Hostname() == "" {
		return nil, &FetchURLValidationError{errors.New("invalid Reactor storage destination")}
	}
	client := GetSSRFProtectedHTTPClient()
	if os.Getenv("ENV") == "dev" && !common.TLSInsecureSkipVerify && (target.Port() == "" || target.Port() == "443") &&
		system_setting.GetFetchSetting().EnableSSRFProtection {
		client = reactorDevUploadClient()
	}
	if client == nil {
		if err := ValidateSSRFProtectedFetchURL(target.String()); err != nil {
			return nil, &FetchURLValidationError{err}
		}
		return nil, ErrReactorStorageClient
	}
	put := *client
	put.Jar = nil
	put.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return put.Do(req)
}
