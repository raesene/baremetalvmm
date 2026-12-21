package image

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The newest kernel can be pages behind the other kinds of release.
func TestLatestAssetURLReadsFurtherPages(t *testing.T) {
	var all []ghRelease
	for i := range 230 {
		all = append(all, ghRelease{TagName: fmt.Sprintf("k8s-rootfs-1.0.%d", i)})
	}
	asset := func(url string) []ghAsset { return []ghAsset{{Name: DefaultKernelName, BrowserDownloadURL: url}} }
	all = append(all,
		ghRelease{TagName: "k8s-kernel-6.6.1", Assets: asset("wrong kind")},
		ghRelease{TagName: "kernel-6.18.3", Assets: asset("newest")},
		ghRelease{TagName: "kernel-6.18.2", Assets: asset("older")})

	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var page int
		fmt.Sscan(r.URL.Query().Get("page"), &page)
		from, to := min((page-1)*100, len(all)), min(page*100, len(all))
		_ = json.NewEncoder(w).Encode(all[from:to])
	}))
	defer srv.Close()
	defer func(old string) { releasesURL = old }(releasesURL)
	releasesURL = srv.URL

	if got := latestAssetURL("kernel-", DefaultKernelName); got != "newest" || requests != 3 {
		t.Errorf("got %q after %d requests, want newest after 3", got, requests)
	}
	// One that is on the first page costs one request
	requests = 0
	all[0].Assets = asset("first")
	if got := latestAssetURL("k8s-rootfs-", DefaultKernelName); got != "first" || requests != 1 {
		t.Errorf("got %q after %d requests, want first after 1", got, requests)
	}
	if releases, err := fetchReleases(); err != nil || len(releases) != len(all) {
		t.Errorf("fetchReleases = %d releases, %v; want %d", len(releases), err, len(all))
	}
}
