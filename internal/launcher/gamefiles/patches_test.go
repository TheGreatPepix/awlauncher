package gamefiles

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TheGreatPepix/awlauncher/internal/download"
)

func testTorrent(name string, files map[string]string, order []string) []byte {
	var stream string
	var list strings.Builder
	for _, f := range order {
		stream += files[f]
		fmt.Fprintf(&list, "d6:lengthi%de4:pathl%d:%see", len(files[f]), len(f), f)
	}
	const piece = 16
	var pieces []byte
	for i := 0; i < len(stream); i += piece {
		sum := sha1.Sum([]byte(stream[i:min(i+piece, len(stream))]))
		pieces = append(pieces, sum[:]...)
	}
	seed := "http://pkg.dl.mail.ru/seed/"
	info := fmt.Sprintf("d5:filesl%se4:name%d:%s12:piece lengthi%de6:pieces%d:%se", list.String(), len(name), name, piece, len(pieces), pieces)
	return []byte(fmt.Sprintf("d4:info%s8:url-list%d:%se", info, len(seed), seed))
}

func TestFindStagedVKPatch(t *testing.T) {
	files := map[string]string{"manifest.xml.gz": "manifest", "app.7z.001": "app", "patch.7z.001": "patch"}
	valid := testTorrent("armoredwarfare_hddiff442-443", files, []string{"manifest.xml.gz", "app.7z.001", "patch.7z.001"})
	incomplete := testTorrent("armoredwarfare_hddiff446-447", map[string]string{"manifest.xml.gz": "manifest"}, []string{"manifest.xml.gz"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/armoredwarfare_hddiff442-443.torrent", "/armoredwarfare_hddiff445-446.torrent":
			w.Write(valid)
		case "/armoredwarfare_hddiff446-447.torrent":
			w.Write(incomplete)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	staged, found, err := findStagedVKPatch(srv.Client(), 442, srv.URL+"/")
	if err != nil || !found || staged.Source != 442 || staged.Destination != 443 {
		t.Fatalf("staged patch = %+v, found %v, error %v", staged, found, err)
	}
	if _, found, err := findStagedVKPatch(srv.Client(), 443, srv.URL+"/"); err != nil || found {
		t.Fatalf("missing patch: found %v, error %v", found, err)
	}
	if _, _, err := findStagedVKPatch(srv.Client(), 445, srv.URL+"/"); err == nil {
		t.Fatal("accepted a torrent for another build")
	}
	if _, _, err := findStagedVKPatch(srv.Client(), 446, srv.URL+"/"); err == nil {
		t.Fatal("accepted a torrent without patch payload")
	}
}

func TestPrefetchLoadsTheNextPatchAndStopsOnRequest(t *testing.T) {
	files := map[string]string{"a.bin": "the next patch, first part", "b.bin": "and its second part"}
	quick := testTorrent("quick", files, []string{"a.bin", "b.bin"})
	slow := testTorrent("slow", map[string]string{"s.bin": "never finishes"}, []string{"s.bin"})
	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/quick.torrent":
			w.Write(quick)
		case r.URL.Path == "/slow.torrent":
			w.Write(slow)
		case strings.HasPrefix(r.URL.Path, "/seed/quick/"):
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(files[strings.TrimPrefix(r.URL.Path, "/seed/quick/")]))
		case r.URL.Path == "/seed/slow/s.bin":
			w.Header().Set("Content-Length", "14")
			w.Write([]byte("nev"))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := download.Transport
	t.Cleanup(func() { download.Transport = old })
	download.Transport = old.Clone()
	download.Transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	sign := func(data []byte) string { sum := sha1.Sum(data); return hex.EncodeToString(sum[:]) }
	cache := t.TempDir()

	next := patchInfo{Source: 1, Destination: 2, TorrentURL: srv.URL + "/quick.torrent", TorrentSHA1: sign(quick)}
	pre := startPrefetch(srv.Client(), cache, next)
	if pre == nil || pre.done == nil {
		t.Fatalf("no background download started: %+v", pre)
	}
	<-pre.done
	meta, ok := pre.stop()
	if !ok || meta.Name != "quick" {
		t.Fatalf("stop returned %v, %+v", ok, meta)
	}
	for name, want := range files {
		if data, _ := os.ReadFile(filepath.Join(patchDir(cache, next), name)); string(data) != want {
			t.Fatalf("%s holds %q", name, data)
		}
	}
	again := startPrefetch(srv.Client(), cache, next)
	if again == nil || again.done == nil {
		t.Fatalf("no prefetch task for a complete payload: %+v", again)
	}
	<-again.done
	if meta, ok := again.stop(); !ok || meta.Name != "quick" {
		t.Fatalf("complete payload was not retained: %+v", meta)
	}

	stuck := patchInfo{Source: 2, Destination: 3, TorrentURL: srv.URL + "/slow.torrent", TorrentSHA1: sign(slow)}
	pre = startPrefetch(srv.Client(), cache, stuck)
	if pre == nil || pre.done == nil {
		t.Fatal("no background download started for the slow patch")
	}
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	if _, ok := pre.stop(); !ok {
		t.Fatal("stop lost the torrent")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stopping took %s", elapsed)
	}

	var none *prefetch
	if _, ok := none.stop(); ok {
		t.Fatal("stopping nothing returned a torrent")
	}
}

func TestPrefetchDoesNotBlockOnTorrent(t *testing.T) {
	entered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
	}))
	defer srv.Close()
	p := patchInfo{Source: 1, Destination: 2, TorrentURL: srv.URL}
	start := time.Now()
	pre := startPrefetch(srv.Client(), t.TempDir(), p)
	if pre == nil || time.Since(start) > 100*time.Millisecond {
		t.Fatal("starting prefetch waited for the torrent request")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("torrent request did not start")
	}
	start = time.Now()
	if _, ok := pre.stop(); ok {
		t.Fatal("cancelled torrent metadata was accepted")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("cancelling torrent metadata did not stop its request")
	}
}
