package torrent

import (
	"crypto/sha1"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func streamTestMeta(files []File, content map[string]string) Meta {
	meta := Meta{Name: "pack", PieceSize: 6, Files: files}
	var stream []byte
	for _, file := range files {
		if file.Padding {
			stream = append(stream, make([]byte, file.Size)...)
		} else {
			stream = append(stream, content[file.Name]...)
		}
	}
	for start := 0; start < len(stream); start += int(meta.PieceSize) {
		end := min(start+int(meta.PieceSize), len(stream))
		sum := sha1.Sum(stream[start:end])
		meta.Hashes = append(meta.Hashes, sum[:]...)
	}
	return meta
}

func TestPieceStreamAcceptsOutOfOrderFilesAndPadding(t *testing.T) {
	files := []File{{Name: "a.bin", Size: 5}, {Name: "padding", Size: 3, Padding: true}, {Name: "b.bin", Size: 7}, {Name: "c.bin", Size: 4}}
	content := map[string]string{"a.bin": "01234", "b.bin": "abcdefg", "c.bin": "XYZ!"}
	stream := newPieceStream(streamTestMeta(files, content))
	stream.observer("b.bin").WriteRange(0, []byte("abc"))
	stream.observer("c.bin").WriteRange(0, []byte("XYZ!"))
	stream.observer("a.bin").WriteRange(0, []byte("01"))
	stream.observer("a.bin").WriteRange(0, []byte("012"))
	stream.observer("a.bin").WriteRange(3, []byte("34"))
	stream.observer("b.bin").WriteRange(3, []byte("defg"))
	bad, ok := stream.result()
	if !ok || len(bad) != 4 {
		t.Fatalf("result = %v, %v", bad, ok)
	}
	for _, broken := range bad {
		if broken {
			t.Fatalf("valid stream has bad pieces: %v", bad)
		}
	}
}

func TestPieceStreamRejectsGapsAndFindsBadFiles(t *testing.T) {
	files := []File{{Name: "a.bin", Size: 5}, {Name: "b.bin", Size: 7}}
	content := map[string]string{"a.bin": "01234", "b.bin": "abcdefg"}
	meta := streamTestMeta(files, content)
	stream := newPieceStream(meta)
	stream.observer("a.bin").WriteRange(1, []byte("1234"))
	if _, ok := stream.result(); ok {
		t.Fatal("a range gap produced a complete result")
	}

	stream = newPieceStream(meta)
	stream.observer("a.bin").WriteRange(0, []byte("01X34"))
	stream.observer("b.bin").WriteRange(0, []byte("abcdefg"))
	bad, ok := stream.result()
	if !ok {
		t.Fatal("complete corrupt stream was rejected")
	}
	if got, want := meta.badFileNames(bad), []string{"a.bin", "b.bin"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("bad files = %v, want %v", got, want)
	}
}

func TestDownloadVerifiesRangesWithResumeAndPadding(t *testing.T) {
	files := []File{{Name: "a.bin", Size: 5}, {Name: "padding", Size: 3, Padding: true}, {Name: "b.bin", Size: 7}}
	content := map[string]string{"a.bin": "01234", "b.bin": "abcdefg"}
	meta := streamTestMeta(files, content)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/pack/")
		data, ok := content[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, name, time.Time{}, strings.NewReader(data))
	}))
	defer srv.Close()
	meta.Webseed = srv.URL + "/"
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.bin.part"), []byte("01"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := meta.Download(srv.Client(), root, 2); err != nil {
		t.Fatal(err)
	}
	for name, want := range content {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s = %q, %v", name, data, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "a.bin.part")); !os.IsNotExist(err) {
		t.Fatal(fmt.Errorf("partial file remains: %v", err))
	}
}
