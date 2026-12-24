package gamefiles

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/TheGreatPepix/awlauncher/internal/download"
	"github.com/TheGreatPepix/awlauncher/internal/httpx"
	"github.com/TheGreatPepix/awlauncher/internal/launcher/torrent"
	"github.com/TheGreatPepix/awlauncher/internal/launcher/vkplay"
)

type vkDistrib struct {
	info       patchInfo
	meta       torrent.Meta
	manifest   Manifest
	compressed []byte
}

func fetchVKDistrib(build int) (vkDistrib, error) {
	client := &http.Client{Timeout: 90 * time.Second}
	info, err := vkplay.LatestDistrib(client)
	if err != nil {
		return vkDistrib{}, err
	}
	if build != 0 && info.Destination != build {
		return vkDistrib{}, fmt.Errorf("the official full client is build %d, but the requested build is %d", info.Destination, build)
	}
	meta, err := fetchTorrent(client, info.TorrentURL, info.TorrentSHA1)
	if err != nil {
		return vkDistrib{}, err
	}
	manifest, compressed, err := fetchFullClientManifest(client, meta, info)
	if err != nil {
		return vkDistrib{}, err
	}
	return vkDistrib{info: info, meta: meta, manifest: manifest, compressed: compressed}, nil
}

// newVKFullFileFallback loads full-client metadata only when a delta actually
// fails. This keeps ordinary updates fast and lets modified or missing source
// files be replaced by their verified destination versions.
func newVKFullFileFallback(build int) deltaFallback {
	var once sync.Once
	var distrib vkDistrib
	var loadErr error
	return func(item ManifestFile, dst string) error {
		once.Do(func() { distrib, loadErr = fetchVKDistrib(build) })
		if loadErr != nil {
			return loadErr
		}
		return downloadVKFullFile(distrib, item, dst)
	}
}

func downloadVKFullFile(distrib vkDistrib, item ManifestFile, dst string) error {
	set, err := distrib.files([]string{item.Name})
	if err != nil {
		return err
	}
	if len(set.Files) != 1 {
		return fmt.Errorf("%s is not present in the official full client", item.Name)
	}
	f := set.Files[0]
	if f.Size != item.Size || !strings.EqualFold(f.Hash, item.MD5) {
		return fmt.Errorf("%s differs between the patch and the official full client", item.Name)
	}
	client := &http.Client{Timeout: 2 * time.Hour, Transport: download.Transport}
	for attempt := 0; attempt < 2; attempt++ {
		if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		sum, err := download.Fetch(context.Background(), download.Request{
			Client: client, URL: f.URL, Dst: dst, Label: item.Name + " (full file)",
			Size: f.Size, NewHash: md5.New,
		})
		if err != nil {
			return err
		}
		ok := sum != nil && strings.EqualFold(hex.EncodeToString(sum), f.Hash)
		if sum == nil {
			ok, err = fileMatches(dst, f.Size, f.Hash, md5.New, nil)
			if err != nil {
				return err
			}
		}
		if ok {
			if item.Modified > 0 {
				m := time.Unix(item.Modified, 0)
				_ = os.Chtimes(dst, m, m)
			}
			return nil
		}
	}
	_ = os.Remove(dst)
	return fmt.Errorf("%s: MD5 mismatch after full-file download", item.Name)
}

func fetchTorrent(client *http.Client, link, sha1 string) (torrent.Meta, error) {
	return fetchTorrentContext(context.Background(), client, link, sha1)
}

func fetchTorrentContext(ctx context.Context, client *http.Client, link, sha1 string) (torrent.Meta, error) {
	data, err := httpx.GetContext(ctx, client, link, 16<<20)
	if err != nil {
		return torrent.Meta{}, err
	}
	if err := download.VerifyHexDigest(data, sha1, "sha1"); err != nil {
		return torrent.Meta{}, fmt.Errorf("torrent: %w", err)
	}
	return torrent.Parse(data)
}

func fetchFullClientManifest(client *http.Client, meta torrent.Meta, distrib patchInfo) (Manifest, []byte, error) {
	var manifestName string
	for _, f := range meta.Files {
		if strings.EqualFold(f.Name, "manifest.xml.gz") {
			manifestName = f.Name
			break
		}
	}
	if manifestName == "" {
		return Manifest{}, nil, errors.New("full client torrent has no file manifest")
	}
	compressed, err := httpx.Get(client, meta.Webseed+url.PathEscape(meta.Name)+"/"+manifestName, 16<<20)
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("file manifest: %w", err)
	}
	manifest, err := parsePatchManifest(compressed, distrib)
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("file manifest: %w", err)
	}
	return manifest, compressed, nil
}

func (d vkDistrib) files(only []string) (fileSet, error) {
	listed := map[string]torrent.File{}
	for _, f := range d.meta.Files {
		if !f.Padding {
			listed[normalizedClientName(f.Name)] = f
		}
	}
	var wanted map[string]bool
	if only != nil {
		wanted = map[string]bool{}
		for _, name := range only {
			wanted[normalizedClientName(name)] = true
		}
	}
	set := fileSet{NewHash: md5.New, Algo: "MD5"}
	for _, f := range d.manifest.NonCompressed.Files {
		key := normalizedClientName(f.Name)
		if wanted != nil && !wanted[key] {
			continue
		}
		delete(wanted, key)
		entry, ok := listed[key]
		if !ok || entry.Size != f.Size {
			return fileSet{}, fmt.Errorf("%s does not match the official full client", f.Name)
		}
		if digest, err := hex.DecodeString(f.MD5); err != nil || len(digest) != md5.Size {
			return fileSet{}, fmt.Errorf("%s has no valid MD5 in the manifest", f.Name)
		}
		set.Files = append(set.Files, remoteFile{
			Path:     f.Name,
			Size:     f.Size,
			Hash:     f.MD5,
			URL:      d.meta.Webseed + url.PathEscape(d.meta.Name) + "/" + entry.Name,
			Modified: f.Modified,
		})
	}
	for name := range wanted {
		return fileSet{}, fmt.Errorf("%s does not match the official full client", name)
	}
	if len(set.Files) == 0 && only == nil {
		return fileSet{}, errors.New("empty VK Play client manifest")
	}
	return set, nil
}

func normalizedClientName(name string) string {
	return strings.ToLower(strings.ReplaceAll(name, `\`, "/"))
}
