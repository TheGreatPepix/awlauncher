package gamefiles

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/TheGreatPepix/awlauncher/internal/download"
	"github.com/TheGreatPepix/awlauncher/internal/launcher/torrent"
	"github.com/TheGreatPepix/awlauncher/internal/platform"
	"github.com/TheGreatPepix/awlauncher/internal/progress"
)

const (
	patchJobs       = 2
	prefetchReserve = 4 << 30
	minBuildMemory  = 768 << 20
	maxBuildMemory  = 16 << 30
)

// buildLimits picks how many deltas are decoded at once and how much memory
// they may hold together: half of the memory that is free right now.
func buildLimits(gameRoot string) (int, int64) {
	jobs := min(max(runtime.NumCPU()/2, 2), 8)
	if !platform.SolidState(gameRoot) {
		jobs = 1
	}
	budget := min(max(platform.MemoryAvailable()/2, minBuildMemory), maxBuildMemory)
	return jobs, budget
}

func patchDownloadJobs(root string) int {
	if platform.SolidState(root) {
		return patchJobs
	}
	return 1
}

func InstallPatches(gameRoot string, patches []patchInfo, keepBackups bool) error {
	if err := EnsureGameClosed(); err != nil {
		return err
	}
	if err := RecoverInstall(gameRoot); err != nil {
		return err
	}
	build, last, err := CurrentBuild(gameRoot)
	if err != nil {
		return fmt.Errorf("read game build: %w", err)
	}
	cacheRoot := CacheDir(gameRoot)
	if err := os.MkdirAll(cacheRoot, 0755); err != nil {
		return err
	}
	client := &http.Client{Timeout: 90 * time.Second}
	var next *prefetch
	defer func() { next.stop() }()
	for i, p := range patches {
		if err := progress.Default.Err(); err != nil {
			return err
		}
		if p.Source != build {
			return errors.New("catalog patch sequence is inconsistent")
		}
		log.Printf("\n=== Patch %d -> %d ===\n", p.Source, p.Destination)
		meta, ok := next.stop()
		next = nil
		if !ok {
			if meta, err = fetchTorrent(client, p.TorrentURL, p.TorrentSHA1); err != nil {
				return err
			}
		}
		payload := patchDir(cacheRoot, p)
		if err := ensureFree(cacheRoot, meta.Missing(payload)); err != nil {
			return err
		}
		if err := meta.Download(patchClient(), payload, patchDownloadJobs(cacheRoot)); err != nil {
			return err
		}
		if i+1 < len(patches) {
			next = startPrefetch(client, cacheRoot, patches[i+1])
		}
		manifest, err := loadManifest(payload, p)
		if err != nil {
			return err
		}
		stage := filepath.Join(cacheRoot, fmt.Sprintf("stage-%d-%d", p.Source, p.Destination))
		if err := os.MkdirAll(stage, 0755); err != nil {
			return err
		}
		jobs, budget := buildLimits(gameRoot)
		if err := ensureFree(cacheRoot, stageSize(stage, manifest)); err != nil {
			return err
		}
		var fallback deltaFallback
		if i+1 == len(patches) {
			// The official full client contains the final build. Use it only for
			// the last patch in a multi-patch sequence.
			fallback = newVKFullFileFallback(p.Destination)
		}
		names, err := stagePatchWithFallback(gameRoot, payload, stage, manifest, jobs, budget, fallback)
		if err != nil {
			return err
		}
		if err := EnsureGameClosed(); err != nil {
			return err
		}
		log.Printf("Files built and verified: %d\n", len(names))
		backup, err := os.MkdirTemp(cacheRoot, fmt.Sprintf("backup-%d-%d-", p.Source, p.Destination))
		if err != nil {
			return err
		}
		if err := installPatch(gameRoot, stage, backup, names, last, p, manifest); err != nil {
			return err
		}
		if keepBackups {
			log.Printf("Patch %d installed. Backups: %s\n", p.Destination, backup)
		} else {
			_ = os.RemoveAll(backup)
			log.Printf("Patch %d installed.\n", p.Destination)
		}
		build, last, err = CurrentBuild(gameRoot)
		if err != nil {
			return err
		}
		if build != p.Destination {
			return errors.New("installed build was not updated")
		}
	}
	CleanupCache(cacheRoot, build)
	return nil
}

func ensureFree(dir string, need int64) error {
	if need <= 0 {
		return nil
	}
	free, err := platform.DiskFree(dir)
	if err != nil || free >= need+gib {
		return nil
	}
	return fmt.Errorf("not enough free space: %s needed", progress.FormatBytes(need+gib))
}

// stageSize is the space the files still missing from the stage folder need.
func stageSize(stage string, manifest Manifest) int64 {
	var need int64
	for _, item := range append(append([]ManifestFile(nil), manifest.Files.Files...), manifest.PatchFiles.Files...) {
		if out, err := SafePath(stage, item.Name); err == nil {
			if st, err := os.Stat(out); err == nil && st.Size() == item.Size {
				continue
			}
		}
		need += item.Size
	}
	return need
}

func patchDir(cacheRoot string, p patchInfo) string {
	return filepath.Join(cacheRoot, fmt.Sprintf("patch-%d-%d", p.Source, p.Destination))
}

func patchClient() *http.Client {
	return &http.Client{Timeout: 2 * time.Hour, Transport: download.Transport}
}

// StagedVKPatch is available on VK Play's download server before its build is
// published in the signed update catalog.
type StagedVKPatch struct {
	Source, Destination int
	meta                torrent.Meta
}

func FindStagedVKPatch(client *http.Client, build int) (StagedVKPatch, bool, error) {
	return findStagedVKPatch(client, build, "http://static.dl.mail.ru/torrents/")
}

func findStagedVKPatch(client *http.Client, build int, baseURL string) (StagedVKPatch, bool, error) {
	next := build + 1
	name := fmt.Sprintf("armoredwarfare_hddiff%d-%d", build, next)
	link := baseURL + name + ".torrent"
	resp, err := client.Get(link)
	if err != nil {
		return StagedVKPatch{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return StagedVKPatch{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return StagedVKPatch{}, false, fmt.Errorf("staged VK Play torrent: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20+1))
	if err != nil {
		return StagedVKPatch{}, false, err
	}
	if len(data) > 16<<20 {
		return StagedVKPatch{}, false, errors.New("staged VK Play torrent is too large")
	}
	meta, err := torrent.Parse(data)
	if err != nil {
		return StagedVKPatch{}, false, fmt.Errorf("staged VK Play torrent: %w", err)
	}
	if meta.Name != name || !hasPatchPayload(meta) {
		return StagedVKPatch{}, false, errors.New("staged VK Play torrent has unexpected files")
	}
	return StagedVKPatch{Source: build, Destination: next, meta: meta}, true, nil
}

// Preload downloads only into the patch cache. InstallPatches later fetches the
// published catalog's signed metadata before applying any cached file.
func (p StagedVKPatch) Preload(gameRoot string) error {
	build, _, err := CurrentBuild(gameRoot)
	if err != nil {
		return err
	}
	if build != p.Source {
		return errors.New("the installed VK Play build changed before preloading")
	}
	cacheRoot := CacheDir(gameRoot)
	if err := os.MkdirAll(cacheRoot, 0755); err != nil {
		return err
	}
	payload := patchDir(cacheRoot, patchInfo{Source: p.Source, Destination: p.Destination})
	missing := p.meta.Missing(payload)
	if missing > 0 {
		if free, err := platform.DiskFree(cacheRoot); err != nil {
			return err
		} else if free < missing+prefetchReserve {
			return fmt.Errorf("not enough free space to preload VK Play patch %d -> %d: %s to download", p.Source, p.Destination, progress.FormatBytes(missing))
		}
	}
	log.Printf("Preloading VK Play patch %d -> %d (%s remaining).\n", p.Source, p.Destination, progress.FormatBytes(missing))
	if err := p.meta.Download(patchClient(), payload, patchDownloadJobs(cacheRoot)); err != nil {
		return err
	}
	log.Printf("VK Play patch %d -> %d is preloaded; installation waits for the official catalog.\n", p.Source, p.Destination)
	return nil
}

func hasPatchPayload(meta torrent.Meta) bool {
	need := map[string]bool{"manifest.xml.gz": false, "app.7z.001": false, "patch.7z.001": false}
	for _, f := range meta.Files {
		if _, ok := need[f.Name]; ok && !f.Padding && f.Size > 0 {
			need[f.Name] = true
		}
	}
	for _, ok := range need {
		if !ok {
			return false
		}
	}
	return true
}

type prefetch struct {
	meta   torrent.Meta
	ok     bool
	cancel context.CancelFunc
	done   chan struct{}
}

func startPrefetch(client *http.Client, cacheRoot string, p patchInfo) *prefetch {
	ctx, cancel := context.WithCancel(context.Background())
	pre := &prefetch{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(pre.done)
		meta, err := fetchTorrentContext(ctx, client, p.TorrentURL, p.TorrentSHA1)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				log.Printf("Could not prepare the background download of patch %d -> %d: %v\n", p.Source, p.Destination, err)
			}
			return
		}
		pre.meta, pre.ok = meta, true
		payload := patchDir(cacheRoot, p)
		missing := meta.Missing(payload)
		if missing == 0 {
			return
		}
		if free, err := platform.DiskFree(cacheRoot); err != nil || free < missing+prefetchReserve {
			return
		}
		log.Printf("Patch %d -> %d downloads in the background meanwhile (%s).\n", p.Source, p.Destination, progress.FormatBytes(missing))
		err = meta.Prefetch(ctx, patchClient(), payload, patchDownloadJobs(cacheRoot), progress.Default.Quiet())
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("The background download of patch %d -> %d stopped: %v; it goes on when that patch is next.\n", p.Source, p.Destination, err)
		}
	}()
	return pre
}

func (p *prefetch) stop() (torrent.Meta, bool) {
	if p == nil {
		return torrent.Meta{}, false
	}
	p.cancel()
	<-p.done
	return p.meta, p.ok
}

func CacheDir(gameRoot string) string {
	dir := filepath.Join(gameRoot, "-gup-", "awlauncher-cache")
	if _, err := os.Stat(dir); err == nil {
		return dir
	}
	old := filepath.Join(gameRoot, "-gup-", "awpatcher-cache")
	if st, err := os.Stat(old); err == nil && st.IsDir() {
		return old
	}
	return dir
}

func EnsureGameClosed() error {
	name, err := platform.RunningProcess(platform.GameExe)
	if err != nil {
		return err
	}
	if name != "" {
		return errors.New("close the game first")
	}
	return nil
}
