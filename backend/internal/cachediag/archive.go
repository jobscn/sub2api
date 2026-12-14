package cachediag

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const archiveBase = "log/cache-misses"

type archiveInfo struct {
	At    time.Time
	Bytes int64
}

type original struct {
	Size int64  `json:"bytes"`
	Hash string `json:"sha256"`
}

type manifest struct {
	Event  Incident `json:"event"`
	Before original `json:"before"`
	After  original `json:"after"`
}

func archivePath(id uint64) string {
	return path.Join(archiveBase, strconv.FormatUint(id, 10))
}

// Only remove files owned by this feature. Never use paths read from metadata.
func removePair(root *os.Root, dir string) bool {
	for _, name := range []string{"before.json", "after.json", "meta.json"} {
		if err := root.Remove(path.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			return false
		}
	}
	err := root.Remove(dir)
	return err == nil || os.IsNotExist(err)
}

func (s *Site) readArchives(now time.Time) map[uint64]Incident {
	found := make(map[uint64]Incident)
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return found
	}
	defer root.Close()
	dir, err := root.Open(archiveBase)
	if err != nil {
		return found
	}
	defer dir.Close()
	entries, _ := dir.ReadDir(-1)
	for _, entry := range entries {
		name := strings.TrimSuffix(entry.Name(), ".partial")
		id, err := strconv.ParseUint(name, 10, 64)
		if err != nil || !entry.IsDir() || name != strconv.FormatUint(id, 10) {
			continue
		}
		d := archivePath(id)
		if entry.Name() != name {
			removePair(root, d+".partial")
			continue
		}
		f, err := root.Open(path.Join(d, "meta.json"))
		if err != nil {
			continue
		}
		var m manifest
		err = json.NewDecoder(io.LimitReader(f, 16<<10)).Decode(&m)
		f.Close()
		if err != nil || m.Event.ID != id || m.Event.Code != Code {
			continue
		}
		s.archives[id] = archiveInfo{m.Event.After.At, m.Before.Size + m.After.Size}
		if now.Sub(m.Event.After.At) >= retention {
			continue
		}
		m.Event.Raw, m.Event.ArchivePath = "unavailable", ""
		if validOriginal(root, d+"/before.json", m.Before) && validOriginal(root, d+"/after.json", m.After) {
			m.Event.Raw, m.Event.ArchivePath = "archived", d
		}
		found[id] = m.Event
	}
	s.cleanup(now)
	return found
}

func validOriginal(root *os.Root, file string, o original) bool {
	info, err := root.Lstat(file)
	return err == nil && info.Mode().IsRegular() && o.Size > 0 && o.Size <= maxBody && info.Size() == o.Size
}

func (s *Site) cleanup(now time.Time) {
	s.mu.Lock()
	var expired []uint64
	for id, info := range s.archives {
		if now.Sub(info.At) >= retention {
			expired = append(expired, id)
		}
	}
	s.mu.Unlock()
	if len(expired) == 0 {
		return
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return
	}
	defer root.Close()
	for _, id := range expired {
		if removePair(root, archivePath(id)) {
			s.mu.Lock()
			delete(s.archives, id)
			s.mu.Unlock()
		}
	}
}

func (s *Site) write(j job) {
	size := int64(len(j.before) + len(j.after))
	s.mu.Lock()
	var used int64
	for _, info := range s.archives {
		used += info.Bytes
	}
	room := used+size <= maxStored && len(s.archives) < maxEvents
	s.mu.Unlock()

	status := "limit"
	if room {
		status = s.archive(j)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if status == "archived" {
		s.archives[j.event.ID] = archiveInfo{j.event.After.At, size}
	}
	for i := len(s.events) - 1; i >= 0; i-- {
		e := &s.events[i]
		if e.ID == j.event.ID {
			e.Raw = status
			if status == "archived" {
				e.ArchivePath = archivePath(e.ID)
			}
			s.dirty = true
			break
		}
	}
	s.memory -= cap(j.before) + cap(j.after)
	s.busy = false
}

// Publish the directory in one rename only after both byte streams and the manifest close.
func (s *Site) archive(j job) string {
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return "io"
	}
	defer root.Close()
	dir := archivePath(j.event.ID)
	temp := dir + ".partial"
	if root.MkdirAll(archiveBase, 0700) != nil || root.Mkdir(temp, 0700) != nil {
		return "io"
	}
	defer removePair(root, temp)
	j.event.ArchivePath, j.event.Raw = dir, "archived"
	m := manifest{Event: j.event}
	var status string
	m.Before, status = s.writeOriginal(root, temp+"/before.json", j.before, j.stop)
	if status != "" {
		return status
	}
	m.After, status = s.writeOriginal(root, temp+"/after.json", j.after, j.stop)
	if status != "" {
		return status
	}
	data, err := json.Marshal(m)
	if err != nil || root.WriteFile(temp+"/meta.json", data, 0600) != nil {
		return "io"
	}
	select {
	case <-j.stop:
		return "disabled"
	default:
	}
	if root.Rename(temp, dir) != nil {
		return "io"
	}
	return "archived"
}

func (s *Site) writeOriginal(root *os.Root, file string, b []byte, stop <-chan struct{}) (original, string) {
	f, err := root.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return original{}, "io"
	}
	hash := sha256.New()
	const chunk = 256 << 10
	for i := 0; i < len(b); i += chunk {
		select {
		case <-stop:
			f.Close()
			return original{}, "disabled"
		default:
		}
		if status := s.pace(stop, i); status != "" {
			f.Close()
			return original{}, status
		}
		part := b[i:min(i+chunk, len(b))]
		if _, err = f.Write(part); err != nil {
			f.Close()
			return original{}, "io"
		}
		hash.Write(part)
	}
	if f.Close() != nil {
		return original{}, "io"
	}
	return original{int64(len(b)), hex.EncodeToString(hash.Sum(nil))}, ""
}

// Keep the existing administrator endpoint for older clients. The UI uses the archive path.
func (s *Site) Download(id uint64, now time.Time, send func(int) io.Writer) (bool, error) {
	s.mu.Lock()
	info, ok := s.archives[id]
	s.mu.Unlock()
	if !ok || now.Sub(info.At) >= retention {
		return false, nil
	}
	select {
	case s.download <- struct{}{}:
		defer func() { <-s.download }()
	default:
		return false, nil
	}
	f, err := os.OpenInRoot(s.dir, filepath.Join(archivePath(id), "after.json"))
	if err != nil {
		return false, err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() <= 0 || stat.Size() > maxBody {
		return false, err
	}
	w := send(int(stat.Size()))
	for remaining := stat.Size(); remaining > 0; {
		n, err := io.CopyN(w, f, min(remaining, 256<<10))
		if err != nil {
			return true, err
		}
		remaining -= n
		if remaining > 0 {
			time.Sleep(125 * time.Millisecond)
		}
	}
	return true, nil
}
