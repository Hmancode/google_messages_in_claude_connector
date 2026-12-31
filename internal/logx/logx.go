// Package logx sets up logging to %LOCALAPPDATA%\gm-reader\gm-reader.log.
//
// gm-reader's own code never logs message text, names or cookies. libgm's
// logs pass through a filter that removes raw data fields (see internal/gm).
// Nothing is written to stdout, which carries the MCP protocol.
package logx

import (
	"io"
	"os"
	"sync"

	"github.com/rs/zerolog"

	"github.com/Hmancode/google_messages_in_claude_connector/internal/gm"
	"github.com/Hmancode/google_messages_in_claude_connector/internal/paths"
)

const maxLogSize = 5 << 20 // rotate at 5 MB

// Open returns the app logger, the libgm logger, and a closer.
func Open(debug bool) (zerolog.Logger, zerolog.Logger, io.Closer, error) {
	p, err := paths.LogFile()
	if err != nil {
		return zerolog.Nop(), zerolog.Nop(), nopCloser{}, err
	}
	f := &rotating{path: p}
	if err := f.open(); err != nil {
		return zerolog.Nop(), zerolog.Nop(), nopCloser{}, err
	}
	level := zerolog.InfoLevel
	if debug {
		level = zerolog.DebugLevel
	}
	app := zerolog.New(f).Level(level).With().Timestamp().Str("component", "gm-reader").Logger()
	return app, gm.LibgmLogger(f, debug), f, nil
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

// rotating is the log file. Past maxLogSize it becomes gm-reader.log.1 and a
// new one starts, so an always-on server's log can't grow forever.
type rotating struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
}

func (r *rotating) open() error {
	if st, err := os.Stat(r.path); err == nil && st.Size() > maxLogSize {
		_ = os.Rename(r.path, r.path+".1")
	}
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	r.f, r.size = f, 0
	if st, err := f.Stat(); err == nil {
		r.size = st.Size()
	}
	return nil
}

func (r *rotating) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return 0, os.ErrClosed
	}
	if r.size > maxLogSize {
		r.f.Close()
		r.f = nil
		if err := r.open(); err != nil {
			return 0, err
		}
	}
	n, err := r.f.Write(b)
	r.size += int64(n)
	return n, err
}

func (r *rotating) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}
