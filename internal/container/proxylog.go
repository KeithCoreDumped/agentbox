package container

import (
	"io"
	"os"
	"sync"
	"time"
)

// keeperLog rotates during the keeper's lifetime, retaining one backup.
type keeperLog struct {
	path  string
	limit int64
}

func (l keeperLog) Write(p []byte) (int, error) {
	if fi, e := os.Stat(l.path); e == nil && fi.Size()+int64(len(p)) > l.limit {
		if e = os.Rename(l.path, l.path+".1"); e != nil {
			return 0, e
		}
	}
	f, e := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return 0, e
	}
	defer f.Close()
	return f.Write(p)
}

type proxyLogWriter struct {
	mu  *sync.Mutex
	out io.Writer
}

func (w proxyLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}

// Follow inode replacement and truncation as well as append. The initial
// contents are printed too, so logs and logs -f show the same starting view.
func followKeeperLog(path string, out io.Writer, done <-chan struct{}) {
	var previous os.FileInfo
	var offset int64
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if f, e := os.Open(path); e == nil {
			fi, e := f.Stat()
			if e == nil {
				if previous == nil || !os.SameFile(previous, fi) || fi.Size() < offset {
					offset = 0
				}
				if _, e = f.Seek(offset, io.SeekStart); e == nil {
					n, _ := io.Copy(out, f)
					offset += n
				}
				previous = fi
			}
			f.Close()
		}
		select {
		case <-done:
			return
		case <-ticker.C:
		}
	}
}
