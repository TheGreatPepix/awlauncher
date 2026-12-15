package torrent

import (
	"bytes"
	"crypto/sha1"
	"sync"
)

type pendingPiece struct {
	data      []byte
	remaining int64
}

type pieceStream struct {
	pieceSize int64
	total     int64
	hashes    []byte
	files     map[string]*pieceFile

	mu      sync.Mutex
	valid   bool
	pending map[int]pendingPiece
	bad     []bool
	done    []bool
}

type pieceFile struct {
	stream    *pieceStream
	start     int64
	size      int64
	processed int64
}

func newPieceStream(meta Meta) *pieceStream {
	s := &pieceStream{
		pieceSize: meta.PieceSize,
		hashes:    meta.Hashes,
		files:     make(map[string]*pieceFile),
		valid:     true,
		pending:   make(map[int]pendingPiece),
	}
	var total int64
	for _, file := range meta.Files {
		total += file.Size
	}
	s.total = total
	if s.pieceSize <= 0 {
		s.valid = false
		return s
	}
	pieces := int((total + s.pieceSize - 1) / s.pieceSize)
	if len(s.hashes) != pieces*sha1.Size {
		s.valid = false
		return s
	}
	s.bad = make([]bool, pieces)
	s.done = make([]bool, pieces)
	var offset int64
	for _, file := range meta.Files {
		f := &pieceFile{stream: s, start: offset, size: file.Size}
		if file.Padding {
			zeros := make([]byte, 32<<10)
			for written := int64(0); written < file.Size; {
				n := min(int64(len(zeros)), file.Size-written)
				f.WriteRange(written, zeros[:n])
				written += n
			}
		} else {
			s.files[file.Name] = f
		}
		offset += file.Size
	}
	return s
}

func (s *pieceStream) observer(name string) *pieceFile {
	if s == nil {
		return nil
	}
	return s.files[name]
}

func (f *pieceFile) WriteRange(offset int64, p []byte) {
	if len(p) == 0 {
		return
	}
	s := f.stream
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.valid {
		return
	}
	end := offset + int64(len(p))
	if offset < 0 || end < offset || end > f.size {
		s.valid = false
		return
	}
	if end <= f.processed {
		return
	}
	if offset < f.processed {
		p = p[f.processed-offset:]
		offset = f.processed
	}
	if offset != f.processed {
		s.valid = false
		return
	}
	s.writeLocked(f.start+offset, p)
	f.processed = end
}

func (s *pieceStream) writeLocked(offset int64, p []byte) {
	for len(p) > 0 && s.valid {
		index := int(offset / s.pieceSize)
		inPiece := offset % s.pieceSize
		pieceStart := int64(index) * s.pieceSize
		pieceSize := min(s.pieceSize, s.total-pieceStart)
		n := min(int64(len(p)), pieceSize-inPiece)
		part, partial := s.pending[index]
		if inPiece == 0 && n == pieceSize && !partial {
			s.finishPieceLocked(index, p[:n])
		} else {
			if !partial {
				part = pendingPiece{data: make([]byte, int(pieceSize)), remaining: pieceSize}
				s.pending[index] = part
			}
			copy(part.data[inPiece:inPiece+n], p[:n])
			part.remaining -= n
			if part.remaining < 0 {
				s.valid = false
				break
			}
			s.pending[index] = part
			if part.remaining == 0 {
				s.finishPieceLocked(index, part.data)
				delete(s.pending, index)
			}
		}
		offset += n
		p = p[n:]
	}
}

func (s *pieceStream) finishPieceLocked(index int, data []byte) {
	if index < 0 || index >= len(s.done) || s.done[index] {
		s.valid = false
		return
	}
	sum := sha1.Sum(data)
	s.bad[index] = !bytes.Equal(sum[:], s.hashes[index*sha1.Size:(index+1)*sha1.Size])
	s.done[index] = true
}

func (s *pieceStream) result() ([]bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.valid {
		return nil, false
	}
	for _, file := range s.files {
		if file.processed != file.size {
			return nil, false
		}
	}
	for _, done := range s.done {
		if !done {
			return nil, false
		}
	}
	return append([]bool(nil), s.bad...), true
}
