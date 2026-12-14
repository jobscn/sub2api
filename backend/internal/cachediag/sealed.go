package cachediag

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"io"
	"os"
)

const chunk = 64 << 10

// Random key per file, never persisted. Unlink while open so a crash leaves no
// snapshots on Linux. The ordered authenticated records bind nonce to offset.
type sealed struct {
	f    *os.File
	a    cipher.AEAD
	size int
}

func seal(body []byte) (*sealed, error) { return sealPaced(body, nil) }

func sealPaced(body []byte, pace func(int) error) (*sealed, error) {
	var key [32]byte
	rand.Read(key[:])
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	a, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp("", "sub2-cache-*")
	if err != nil {
		return nil, err
	}
	if err = os.Remove(f.Name()); err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	buf := make([]byte, chunk+a.Overhead())
	var nonce [12]byte
	for i := 0; i < len(body); i += chunk {
		if pace != nil {
			if err := pace(i); err != nil {
				f.Close()
				return nil, err
			}
		}
		binary.BigEndian.PutUint64(nonce[4:], uint64(i))
		if _, err = f.Write(a.Seal(buf[:0], nonce[:], body[i:min(i+chunk, len(body))], nil)); err != nil {
			f.Close()
			return nil, err
		}
	}
	return &sealed{f, a, len(body)}, nil
}
func (s *sealed) write(w io.Writer) error {
	return s.writeRange(w, 0, s.size)
}
func (s *sealed) writeRange(w io.Writer, start, end int) error {
	buf := make([]byte, chunk+s.a.Overhead())
	var nonce [12]byte
	for i := start / chunk * chunk; i < end; i += chunk {
		binary.BigEndian.PutUint64(nonce[4:], uint64(i))
		part := buf[:min(chunk, s.size-i)+s.a.Overhead()]
		if _, err := s.f.ReadAt(part, int64(i+i/chunk*s.a.Overhead())); err != nil {
			return err
		}
		raw, err := s.a.Open(part[:0], nonce[:], part, nil)
		if err != nil {
			return err
		}
		partRaw := raw[max(0, start-i):min(len(raw), end-i)]
		n, err := w.Write(partRaw)
		if err == nil && n != len(partRaw) {
			return io.ErrShortWrite
		}
		if err != nil {
			return err
		}
	}
	return nil
}
func (s *sealed) close() {
	if s != nil {
		s.f.Close()
	}
}
