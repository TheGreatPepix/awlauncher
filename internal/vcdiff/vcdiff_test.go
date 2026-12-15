package vcdiff_test

import (
	"bytes"
	"testing"

	"github.com/TheGreatPepix/awlauncher/internal/vcdiff"
)

// TestFacadeRoundTrip exercises the public API end to end: encode a delta from a
// source to a target and decode it back, via both the package-level functions
// and a reusable Encoder.
func TestFacadeRoundTrip(t *testing.T) {
	source := bytes.Repeat([]byte("the quick brown fox\n"), 200)
	target := append(append([]byte{}, source[:1500]...), append([]byte("EDIT"), source[1600:]...)...)

	// Package-level EncodeBytes + Decode.
	delta := vcdiff.EncodeBytes(source, target)
	var out bytes.Buffer
	n, err := vcdiff.Decode(source, bytes.NewReader(delta), &out)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if int(n) != len(target) || !bytes.Equal(out.Bytes(), target) {
		t.Fatal("package-level round-trip mismatch")
	}

	out.Reset()
	n, err = vcdiff.DecodeWithCapacity(source, bytes.NewReader(delta), &out, int64(len(target)))
	if err != nil || int(n) != len(target) || !bytes.Equal(out.Bytes(), target) {
		t.Fatalf("sized round-trip: n=%d, err=%v", n, err)
	}

	// Streaming Encode.
	var deltaBuf bytes.Buffer
	if err := vcdiff.Encode(source, target, &deltaBuf); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !bytes.Equal(deltaBuf.Bytes(), delta) {
		t.Fatal("Encode and EncodeBytes disagree")
	}

	// Reusable Encoder produces identical output.
	enc := vcdiff.NewEncoder()
	if got := enc.EncodeBytes(source, target); !bytes.Equal(got, delta) {
		t.Fatal("Encoder output differs from package-level EncodeBytes")
	}
}
