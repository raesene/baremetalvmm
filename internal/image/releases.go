package image

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ghRelease represents a GitHub release (subset of fields we need)
type ghRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []ghAsset `json:"assets"`
}

// ghAsset represents a GitHub release asset
type ghAsset struct {
	Name               string    `json:"name"`
	BrowserDownloadURL string    `json:"browser_download_url"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// maxReleasePages bounds how far back the release listing is read.
const maxReleasePages = 5

// releasesURL is replaced in tests.
var releasesURL = GitHubAPI

// fetchReleases returns the project's GitHub releases, newest first.
func fetchReleases() ([]ghRelease, error) {
	var releases []ghRelease
	for page := 1; page <= maxReleasePages; page++ {
		pageReleases, more, err := fetchReleasePage(page)
		if err != nil {
			return nil, err
		}
		releases = append(releases, pageReleases...)
		if !more {
			break
		}
	}
	return releases, nil
}

// fetchReleasePage returns one page of the project's GitHub releases, newest
// first, and whether there may be more after it.
func fetchReleasePage(page int) ([]ghRelease, bool, error) {
	const perPage = 100
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(fmt.Sprintf("%s?per_page=%d&page=%d", releasesURL, perPage, page))
	if err != nil {
		return nil, false, fmt.Errorf("failed to query GitHub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("GitHub API returned %s", resp.Status)
	}
	var releases []ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
		return nil, false, fmt.Errorf("failed to parse GitHub response: %w", err)
	}
	return releases, len(releases) == perPage, nil
}

// latestAssetURL returns the download URL of an asset in the newest release
// whose tag starts with prefix, or "" if there is none or GitHub can't be
// reached. The repository publishes several kinds of release, so the newest of
// one kind can be a long way down the list.
func latestAssetURL(prefix, assetName string) string {
	for page := 1; page <= maxReleasePages; page++ {
		releases, more, err := fetchReleasePage(page)
		if err != nil {
			return ""
		}
		for _, rel := range releases {
			if !strings.HasPrefix(rel.TagName, prefix) {
				continue
			}
			for _, asset := range rel.Assets {
				if asset.Name == assetName {
					return asset.BrowserDownloadURL
				}
			}
		}
		if !more {
			break
		}
	}
	return ""
}

// AvailableRelease represents a downloadable asset from GitHub releases
type AvailableRelease struct {
	Tag         string // e.g. "kernel-6.1.172"
	AssetName   string // e.g. "vmlinux.bin"
	DownloadURL string
	LocalName   string // name it will be saved as locally
	Type        string // "kernel" or "rootfs"
	Description string
	Downloaded  bool // whether already present locally
	// Published is when the release asset was last uploaded. Kernels are
	// re-released as -rN and k8s rootfs images replaced in place.
	Published time.Time
	// Outdated is set when the local copy predates Published.
	Outdated bool
}

// ListAvailableReleases queries GitHub for all downloadable kernel and rootfs releases
func (m *Manager) ListAvailableReleases() ([]AvailableRelease, error) {
	releases, err := fetchReleases()
	if err != nil {
		return nil, err
	}
	m.saveReleaseCache(releases)
	return m.availableReleases(releases), nil
}

// releaseSpec is one kind of kernel or rootfs release.
type releaseSpec struct {
	prefix    string
	asset     string
	localName string
	typ       string
	descFn    func(string) string
}

// defaultSeries is for kernels released for several LTS series: this series gets the
// spec's local name, the others <local name>-<series>, as their
// release notes name them.
var defaultSeries = map[string]string{
	"security-kernel-": "6.12",
	"kasan-kernel-":    "6.12",
}

// releaseSpecs lists the kinds of release vmm can download.
var releaseSpecs = []releaseSpec{
	{"kernel-", "vmlinux.bin", DefaultKernelName, "kernel",
		func(tag string) string { return "General-purpose VM kernel (" + tag + ")" }},
	{"k8s-kernel-", "k8s-vmlinux.bin", "k8s-kernel", "kernel",
		func(tag string) string { return "Kubernetes cluster kernel (" + tag + ", Cilium/BPF)" }},
	{"security-kernel-", "security-vmlinux.bin", "security-kernel", "kernel",
		func(tag string) string { return "Security testing kernel (" + tag + ", broad module coverage)" }},
	{"kasan-kernel-", "kasan-vmlinux.bin", "kasan-kernel", "kernel",
		func(tag string) string { return "KASAN security kernel (" + tag + ", memory sanitizer)" }},
	{"nested-kernel-", "nested-vmlinux.bin", "nested-kernel", "kernel",
		func(tag string) string { return "Nested virtualization kernel (" + tag + ", KVM)" }},
	{"cifs-vuln-kernel-", "cifs-vuln-vmlinux.bin", "cifs-vuln-kernel", "kernel",
		func(tag string) string { return "CIFS vuln testing kernel (" + tag + ", CVE-2026-46243)" }},
	{"rootfs-", "rootfs.ext4.gz", "rootfs", "rootfs",
		func(tag string) string { return "Ubuntu 24.04 base rootfs (" + tag + ")" }},
	{"k8s-rootfs-", "k8s-rootfs.ext4.gz", "", "rootfs",
		func(tag string) string { return "Kubernetes rootfs (" + tag + ", kubeadm/containerd)" }},
	{"security-rootfs-", "security-rootfs.ext4.gz", "security-rootfs", "rootfs",
		func(_ string) string { return "Security rootfs (Ubuntu 26.04, container/K8s tools)" }},
	{"dev-rootfs-", "dev-rootfs.ext4.gz", "dev-rootfs", "rootfs",
		func(_ string) string { return "Dev rootfs (Ubuntu 26.04, development tools)" }},
}

// availableReleases picks the newest downloadable release of each kernel
// and rootfs (each k8s minor version for k8s rootfs) and compares it with
// the local copy.
func (m *Manager) availableReleases(releases []ghRelease) []AvailableRelease {
	seen := make(map[string]bool)
	var result []AvailableRelease

	for _, rel := range releases {
		for _, spec := range releaseSpecs {
			if !strings.HasPrefix(rel.TagName, spec.prefix) {
				continue
			}
			// The newest release of each artifact (each series of a
			// multi-series kernel) wins; releases are newest first.
			seenKey := spec.prefix
			localName := spec.localName
			if def, ok := defaultSeries[spec.prefix]; ok {
				series := kernelSeries(strings.TrimPrefix(rel.TagName, spec.prefix))
				if series == "" {
					continue
				}
				seenKey += series
				if series != def {
					localName += "-" + series
				}
			}
			if localName != "" && seen[seenKey] {
				continue
			}
			for _, asset := range rel.Assets {
				if asset.Name != spec.asset {
					continue
				}
				if localName == "" && spec.prefix == "k8s-rootfs-" {
					version := strings.TrimPrefix(rel.TagName, "k8s-rootfs-")
					localName = "k8s-" + version
					// Only show latest patch per minor version (e.g., latest 1.36.x)
					parts := strings.SplitN(version, ".", 3)
					if len(parts) >= 2 {
						minorKey := spec.prefix + parts[0] + "." + parts[1]
						if seen[minorKey] {
							continue
						}
						seen[minorKey] = true
					}
				}

				localTime, downloaded := m.localModTime(spec.typ, localName)

				result = append(result, AvailableRelease{
					Tag:         rel.TagName,
					AssetName:   asset.Name,
					DownloadURL: asset.BrowserDownloadURL,
					LocalName:   localName,
					Type:        spec.typ,
					Description: spec.descFn(rel.TagName),
					Downloaded:  downloaded,
					Published:   asset.UpdatedAt,
					Outdated:    downloaded && localTime.Before(asset.UpdatedAt),
				})
				seen[seenKey] = true
			}
		}
	}

	return result
}

// kernelSeries returns the LTS series of a kernel release version
// ("6.12.113-r3" -> "6.12"), or "".
func kernelSeries(version string) string {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 3 {
		return ""
	}
	return parts[0] + "." + parts[1]
}

// FindReleaseURL looks up a release download URL by tag and asset type (kernel or rootfs).
// It queries GitHub for available releases and returns the URL for the matching entry.
func (m *Manager) FindReleaseURL(tag, assetType string) (string, error) {
	releases, err := m.ListAvailableReleases()
	if err != nil {
		return "", fmt.Errorf("failed to list releases: %w", err)
	}
	for _, rel := range releases {
		if rel.Tag == tag && rel.Type == assetType {
			return rel.DownloadURL, nil
		}
	}
	return "", fmt.Errorf("release %q (type %s) not found", tag, assetType)
}
