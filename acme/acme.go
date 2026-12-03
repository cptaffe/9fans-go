// Package acme is a simple interface for interacting with acme windows.
//
// Many of the functions in this package take a format string and optional
// parameters.  In the documentation, the notation format, ... denotes the result
// of formatting the string and arguments using fmt.Sprintf.
package acme // import "9fans.net/go/acme"

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"os"
	"path"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"9fans.net/go/draw"
	"9fans.net/go/plan9"
	"9fans.net/go/plan9/client"
)

// Fsys is a connection to a running acme instance.
// Obtain one with Mount; simple tools use the package-level functions
// which delegate to an internal default Fsys initialised via sync.Once.
type Fsys struct {
	fs   *client.Fsys
	conn *client.Conn // set by Mount; nil for the default Fsys and on Plan 9
}

// Close closes the connection to acme represented by f, which ends any
// pending reads on it.  Only meaningful for Fsys values obtained via Mount;
// do not call on the default Fsys (obtained implicitly by package-level
// functions).
func (f *Fsys) Close() error {
	err := f.fs.Close()
	if f.conn != nil {
		if cerr := f.conn.Close(); err == nil {
			err = cerr
		}
	}
	return err
}

// New creates a new acme window on this connection.
func (f *Fsys) New() (*Win, error) {
	fid, err := f.fs.Open("new/ctl", plan9.ORDWR)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 100)
	n, err := fid.Read(buf)
	if err != nil {
		fid.Close()
		return nil, err
	}
	a := strings.Fields(string(buf[0:n]))
	if len(a) == 0 {
		fid.Close()
		return nil, errors.New("short read from acme/new/ctl")
	}
	id, err := strconv.Atoi(a[0])
	if err != nil {
		fid.Close()
		return nil, errors.New("invalid window id in acme/new/ctl: " + a[0])
	}
	return f.Open(id, fid)
}

// Open connects to the existing window with the given id on this connection.
// If ctl is non-nil it is used as the window's control file (ownership transferred).
func (f *Fsys) Open(id int, ctl *client.Fid) (*Win, error) {
	if ctl == nil {
		var err error
		ctl, err = f.fs.Open(fmt.Sprintf("%d/ctl", id), plan9.ORDWR)
		if err != nil {
			return nil, err
		}
	}
	w := new(Win)
	w.fs = f.fs
	w.id = id
	w.ctl = ctl
	windowsMu.Lock()
	w.prev = last
	if last != nil {
		last.next = w
	} else {
		windows = w
	}
	last = w
	windowsMu.Unlock()
	return w, nil
}

// Windows returns a list of the existing acme windows on this connection.
func (f *Fsys) Windows() ([]WinInfo, error) {
	index, err := f.fs.Open("index", plan9.OREAD)
	if err != nil {
		return nil, err
	}
	defer index.Close()
	data, err := ioutil.ReadAll(index)
	if err != nil {
		return nil, err
	}
	var infos []WinInfo
	for _, line := range strings.Split(string(data), "\n") {
		if len(line) == 0 {
			continue
		}
		var info WinInfo
		tag, err := splitFields(line,
			&info.ID,
			&info.TagLen,
			&info.BodyLen,
			&info.IsDir,
			&info.IsModified,
		)
		if err != nil {
			log.Printf("acme: skipping malformed index line %q: %v", line, err)
			continue
		}
		i := strings.Index(tag, " Del Snarf ")
		if i == -1 {
			log.Printf("acme: cannot find filename in tag %q, skipping", tag)
			continue
		}
		info.Name = tag[:i]
		info.Tag = tag[i:]
		infos = append(infos, info)
	}
	return infos, nil
}

// Log returns a reader for the acme log file on this connection.
func (f *Fsys) Log() (*LogReader, error) {
	fid, err := f.fs.Open("log", plan9.OREAD)
	if err != nil {
		return nil, err
	}
	return &LogReader{f: fid}, nil
}

// A Win represents a single acme window and its control files.
type Win struct {
	fs     *client.Fsys
	id     int
	ctl    *client.Fid
	tag    *client.Fid
	body   *client.Fid
	addr   *client.Fid
	event  *client.Fid
	data   *client.Fid
	xdata  *client.Fid
	errors *client.Fid
	seq    *client.Fid
	ebuf   *bufio.Reader

	logmu      sync.Mutex  // guards log and elbuf, which Reset and CloseFiles clear
	log        *client.Fid // concurrently with a ReadLog blocked on it
	elbuf      *bufio.Reader
	c          chan *Event
	elc        chan *WinLogEvent
	next, prev *Win
	buf        []byte
	e2, e3, e4 Event
	name       string

	errorPrefix string
}

var windowsMu sync.Mutex
var windows, last *Win
var autoExit bool

var defaultFsys *Fsys
var defaultErr error
var defaultOnce sync.Once

// defaultFS returns the lazily-initialised default Fsys, calling
// mountAcme exactly once.  Mirrors the upstream fsysOnce.Do(mountAcme) pattern.
func defaultFS() (*Fsys, error) {
	defaultOnce.Do(mountAcme)
	return defaultFsys, defaultErr
}

// AutoExit sets whether to call os.Exit the next time the last managed acme window is deleted.
// If there are no acme windows at the time of the call, the exit does not happen until one
// is created and then deleted.
func AutoExit(exit bool) {
	windowsMu.Lock()
	defer windowsMu.Unlock()
	autoExit = exit
}

// New creates a new acme window using the default connection.
func New() (*Win, error) {
	f, err := defaultFS()
	if err != nil {
		return nil, err
	}
	return f.New()
}

type WinInfo struct {
	ID int
	// TagLen holds the length of the tag in runes.
	TagLen int
	// TagLen holds the length of the body in runes.
	BodyLen    int
	IsDir      bool
	IsModified bool
	// Name and Tag are only populated when the
	// WinInfo has been obtained by calling the Windows
	// function, as they're not available by reading the ctl file.

	// Name holds the filename of the window.
	Name string

	// Tag holds the rest of the tag after the filename.
	Tag string

	// The Size and History fields can only be non-nil
	// when WinInfo has been obtained by calling
	// the Win.Info method, because that information
	// isn't available as part of the index file.
	Size *WinSizeInfo
}

type WinSizeInfo struct {
	Width    int
	Font     string
	TabWidth int
}

// A LogReader provides read access to the acme log file.
type LogReader struct {
	f   *client.Fid
	buf [8192]byte
}

func (r *LogReader) Close() error {
	return r.f.Close()
}

// A LogEvent is a single event in the acme log file.
type LogEvent struct {
	ID   int
	Op   string
	Name string
}

// Read reads an event from the acme log file.
func (r *LogReader) Read() (LogEvent, error) {
	return r.ReadContext(context.Background())
}

// ReadContext is like Read, but if ctx is done before an event comes,
// it abandons the read and returns ctx.Err().
func (r *LogReader) ReadContext(ctx context.Context) (LogEvent, error) {
	n, err := r.f.ReadContext(ctx, r.buf[:])
	if err != nil {
		return LogEvent{}, err
	}
	f := strings.SplitN(string(r.buf[:n]), " ", 3)
	if len(f) != 3 {
		return LogEvent{}, fmt.Errorf("malformed log event")
	}
	id, _ := strconv.Atoi(f[0])
	op := f[1]
	name := f[2]
	name = strings.TrimSpace(name)
	return LogEvent{id, op, name}, nil
}

// ErrSeqMismatch is returned by a guarded operation (Win.ReadBody, Win.Style,
// Win.ReadLog, and data access) when the body has moved past the seq armed
// with WriteSeq or ReadWriteSeq.  Re-read the seq, arm it again and retry;
// for ReadLog, call Win.Reset first.
//
// ErrSeqMismatch is a client.Error so that errors.Is correctly matches it
// through any wrapping layer using value equality on the underlying string.
var ErrSeqMismatch client.Error = "seq mismatch"

// Log returns a reader for the acme log file using the default connection.
func Log() (*LogReader, error) {
	f, err := defaultFS()
	if err != nil {
		return nil, err
	}
	return f.Log()
}

// Windows returns a list of the existing acme windows using the default connection.
func Windows() ([]WinInfo, error) {
	f, err := defaultFS()
	if err != nil {
		return nil, err
	}
	return f.Windows()
}

// Show looks and causes acme to show the window with the given name,
// returning that window.
// If this process has not created a window with the given name
// (or if any such window has since been deleted),
// Show returns nil.
func Show(name string) *Win {
	windowsMu.Lock()
	defer windowsMu.Unlock()

	for w := windows; w != nil; w = w.next {
		if w.name == name {
			if err := w.Ctl("show"); err != nil {
				w.dropLocked()
				return nil
			}
			return w
		}
	}
	return nil
}

// Open connects to the existing window with the given id using the default connection.
// If ctl is non-nil it is used as the window's control file (ownership transferred).
func Open(id int, ctl *client.Fid) (*Win, error) {
	f, err := defaultFS()
	if err != nil {
		return nil, err
	}
	return f.Open(id, ctl)
}

// Addr writes format, ... to the window's addr file.
func (w *Win) Addr(format string, args ...interface{}) error {
	return w.Fprintf("addr", format, args...)
}

// ReadBody reads the complete body of the window.
// A fresh fid is opened on each call so reading always starts at offset zero,
// regardless of how much was read by any previous call.
func (w *Win) ReadBody() ([]byte, error) {
	fid, err := w.fs.Open(fmt.Sprintf("%d/body", w.id), plan9.OREAD)
	if err != nil {
		return nil, err
	}
	defer fid.Close()
	return io.ReadAll(fid)
}

// ReadData reads the runes [q0, q1) of the body.  It opens xdata afresh, so
// the open takes a seq guard armed just before; see the seq file notes.
func (w *Win) ReadData(q0, q1 int) ([]byte, error) {
	if err := w.Addr("#%d,#%d", q0, q1); err != nil {
		return nil, err
	}
	fid, err := w.fs.Open(fmt.Sprintf("%d/xdata", w.id), plan9.OREAD)
	if err != nil {
		return nil, err
	}
	defer fid.Close()
	return io.ReadAll(fid)
}

// Spans writes data, lines of "start length name", to the window's spans
// file.  Acme applies them as the file is closed: without an address they
// replace all the window's spans, and after Addr those in the address, so
// empty data clears them.
func (w *Win) Spans(data []byte) error {
	fid, err := w.fs.Open(fmt.Sprintf("%d/spans", w.id), plan9.OWRITE)
	if err != nil {
		return err
	}
	defer fid.Close()
	if _, err = fid.Write(data); err != nil {
		if errors.Is(err, ErrSeqMismatch) {
			return ErrSeqMismatch
		}
		return err
	}
	return nil
}

// Styles returns acme's styles file, its theme, followed by the window's,
// its own: lines of a name and its colors, where a later line for a name
// wins.
func (w *Win) Styles() ([]byte, error) {
	var b []byte
	for _, name := range []string{"styles", fmt.Sprintf("%d/styles", w.id)} {
		fid, err := w.fs.Open(name, plan9.OREAD)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(fid)
		fid.Close()
		if err != nil {
			return nil, err
		}
		b = append(b, data...)
	}
	return b, nil
}

// The seq file works like addr.  Writing N arms a guard on the window.  The
// next open of body, data, xdata, spans or log takes the guard onto that
// open file: every read and write through it then fails with ErrSeqMismatch
// once the body has moved past N, and a log opened under a guard starts at
// N.  Acme resets the guard when seq is opened with no other opens, so Win
// keeps its seq file open (like addr) and its guards survive other clients
// reading seq.  Arm immediately before the guarded open: another client
// arming in between replaces the guard, as with addr.

// ReadSeq reads the window's current edit sequence number from its seq file.
// The seq number advances by one on every body insert or delete.
func (w *Win) ReadSeq() (int, error) {
	fid, err := w.fid("seq")
	if err != nil {
		return 0, err
	}
	return readSeq(fid)
}

func readSeq(fid *client.Fid) (int, error) {
	var buf [64]byte
	n, err := fid.ReadAt(buf[:], 0)
	if err != nil && err != io.EOF {
		return 0, err
	}
	seq, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil {
		return 0, fmt.Errorf("parse seq %q: %w", strings.TrimSpace(string(buf[:n])), err)
	}
	return seq, nil
}

// WriteSeq arms the window's seq guard with n; see the seq file notes above.
// The write itself always succeeds.
func (w *Win) WriteSeq(n int) error {
	fid, err := w.fid("seq")
	if err != nil {
		return err
	}
	_, err = fid.WriteAt([]byte(strconv.Itoa(n)), 0)
	return err
}

// isMissingSeq reports whether err from opening <id>/seq means the window
// exists but has no seq file (an acme without seq support), as opposed to
// the window being gone.  Over 9P the walk stops at seq and the client
// reports "file 'N/seq' not found"; a missing window fails at the first
// element with acme's "file does not exist".
func isMissingSeq(err error, id int) bool {
	msg := err.Error()
	return msg == fmt.Sprintf("file '%d/seq' not found", id) ||
		strings.HasSuffix(msg, "/seq' file does not exist") // native Plan 9
}

// A WinLogEvent is a single body-edit event read from a window's log file.
//
// The format mirrors the acme event file:
//
//	op q0 q1 flags nr [text]
//
// Op is 'I' (insert) or 'D' (delete).
// For both operations Q0 and Q1 delimit the affected rune range [Q0, Q1).
// For inserts, Q1 == Q0 + rune count.
// Nr is the number of runes in Text (0 when the text field is absent,
// e.g. when the insertion was larger than acme's event-size limit).
// Text holds the inserted runes encoded as UTF-8; it is nil when Nr == 0.
type WinLogEvent struct {
	Op     byte
	Q0, Q1 int
	Nr     int    // runes in Text (0 if text was omitted)
	Text   []byte // UTF-8; nil when Nr == 0
}

// ReadWriteSeq arms the window's seq guard with its current seq and returns
// that seq, so the caller can initialise its own counter.  The next guarded
// open (see the seq file notes above) sees the body at that seq or fails
// with ErrSeqMismatch.  If the window has no seq file (older acme),
// ReadWriteSeq returns (0, nil) and arms nothing.
func (w *Win) ReadWriteSeq() (int, error) {
	fid, err := w.fid("seq")
	if err != nil {
		if isMissingSeq(err, w.id) {
			return 0, nil
		}
		return 0, err
	}
	seq, err := readSeq(fid)
	if err != nil {
		return 0, err
	}
	if _, err := fid.WriteAt([]byte(strconv.Itoa(seq)), 0); err != nil {
		return 0, err
	}
	return seq, nil
}

// Reset closes the window's log file, ending any ReadLog blocked on it.
// The next ReadLog or OpenLog opens it again, at the position of a seq
// guard armed just before, or else at the end of the log.
func (w *Win) Reset() {
	w.logmu.Lock()
	defer w.logmu.Unlock()
	if w.log != nil {
		w.log.Close()
		w.log = nil
	}
	w.elbuf = nil
}

// OpenLog opens the window's log file now rather than at the first ReadLog,
// so that it takes a seq guard armed just before (ReadWriteSeq or WriteSeq)
// as its starting position.  It does nothing if the log is already open.
func (w *Win) OpenLog() error {
	_, err := w.logReader()
	return err
}

// logReader returns the buffered reader for the window's log file, opening
// the file if needed.
func (w *Win) logReader() (*bufio.Reader, error) {
	w.logmu.Lock()
	defer w.logmu.Unlock()
	if w.elbuf == nil {
		fid, err := w.fid("log")
		if err != nil {
			return nil, err
		}
		w.elbuf = bufio.NewReader(fid)
	}
	return w.elbuf, nil
}

// ReadLog reads the next edit event from the window's per-window log file.
//
// The wire format is:
//
//	op SP q0 SP q1 SP flags SP nr SP [text] \n
//
// where text is exactly nr runes of UTF-8 and may contain embedded newlines.
// ReadLog therefore parses the header field-by-field (like ReadEvent) rather
// than using ReadString so that embedded newlines inside inserted text do not
// truncate the parse.
func (w *Win) ReadLog() (*WinLogEvent, error) {
	// The reader is taken under logmu but read without it, so that a
	// concurrent Reset or CloseFiles can close the file and end the read with
	// an I/O error.
	elbuf, err := w.logReader()
	if err != nil {
		return nil, err
	}

	// getLogC reads one rune.  An ErrSeqMismatch response from acme arrives
	// as a 9P error string read through bufio; surface it correctly.
	getLogC := func() (rune, error) {
		r, _, err := elbuf.ReadRune()
		if err != nil {
			if errors.Is(err, ErrSeqMismatch) {
				return 0, ErrSeqMismatch
			}
			return 0, err
		}
		return r, nil
	}

	// getLogN reads a decimal integer terminated by a single space.
	getLogN := func() (int, error) {
		n := 0
		for {
			c, err := getLogC()
			if err != nil {
				return 0, err
			}
			if c == ' ' {
				return n, nil
			}
			if c < '0' || c > '9' {
				return 0, fmt.Errorf("log: expected digit or space, got %q", c)
			}
			n = n*10 + int(c-'0')
		}
	}

	e := &WinLogEvent{}

	// op
	op, err := getLogC()
	if err != nil {
		return nil, err
	}
	e.Op = byte(op)

	// space after op
	if _, err := getLogC(); err != nil {
		return nil, err
	}

	// q0 SP q1 SP flags SP nr SP
	if e.Q0, err = getLogN(); err != nil {
		return nil, fmt.Errorf("log q0: %w", err)
	}
	if e.Q1, err = getLogN(); err != nil {
		return nil, fmt.Errorf("log q1: %w", err)
	}
	if _, err = getLogN(); err != nil { // flags (ignored)
		return nil, fmt.Errorf("log flags: %w", err)
	}
	if e.Nr, err = getLogN(); err != nil {
		return nil, fmt.Errorf("log nr: %w", err)
	}

	// text: exactly e.Nr runes, then a trailing \n
	if e.Nr > 0 {
		runes := make([]rune, e.Nr)
		for i := range runes {
			runes[i], err = getLogC()
			if err != nil {
				return nil, fmt.Errorf("log text[%d]: %w", i, err)
			}
		}
		e.Text = []byte(string(runes))
	}
	// consume trailing \n
	if _, err = getLogC(); err != nil {
		return nil, fmt.Errorf("log trailing newline: %w", err)
	}

	return e, nil
}

// LogChan returns a channel on which per-window body-edit events are
// delivered.  The first call starts a goroutine; subsequent calls return
// the same channel.  The channel is closed when the log file returns an
// error (typically because the window was deleted).
func (w *Win) LogChan() <-chan *WinLogEvent {
	if w.elc == nil {
		w.elc = make(chan *WinLogEvent)
		go w.editLogReader()
	}
	return w.elc
}

func (w *Win) editLogReader() {
	for {
		e, err := w.ReadLog()
		if err != nil {
			break
		}
		w.elc <- e
	}
	close(w.elc)
}

// CloseFiles closes all the open files associated with the window w.
// (These file descriptors are cached across calls to Ctl, etc.)
func (w *Win) CloseFiles() {
	w.ctl.Close()
	w.ctl = nil

	w.body.Close()
	w.body = nil

	w.addr.Close()
	w.addr = nil

	w.tag.Close()
	w.tag = nil

	w.event.Close()
	w.event = nil
	w.ebuf = nil

	w.data.Close()
	w.data = nil

	w.xdata.Close()
	w.xdata = nil

	w.errors.Close()
	w.errors = nil

	w.seq.Close()
	w.seq = nil

	w.Reset()
}

// Ctl writes the command format, ... to the window's ctl file.
func (w *Win) Ctl(format string, args ...interface{}) error {
	return w.Fprintf("ctl", format+"\n", args...)
}

// Winctl deletes the window, writing `del' (or, if sure is true, `delete') to the ctl file.
func (w *Win) Del(sure bool) error {
	cmd := "del"
	if sure {
		cmd = "delete"
	}
	return w.Ctl(cmd)
}

// DeleteAll deletes all windows.
func DeleteAll() {
	for w := windows; w != nil; w = w.next {
		w.Ctl("delete")
	}
}

func (w *Win) OpenEvent() error {
	_, err := w.fid("event")
	return err
}

func (w *Win) fid(name string) (*client.Fid, error) {
	var f **client.Fid
	var mode uint8 = plan9.ORDWR
	switch name {
	case "addr":
		f = &w.addr
	case "body":
		f = &w.body
	case "ctl":
		f = &w.ctl
	case "data":
		f = &w.data
	case "event":
		f = &w.event
	case "tag":
		f = &w.tag
	case "xdata":
		f = &w.xdata
	case "errors":
		f = &w.errors
		mode = plan9.OWRITE
	case "log":
		f = &w.log
		mode = plan9.OREAD
	case "seq":
		f = &w.seq
	default:
		return nil, errors.New("unknown acme file: " + name)
	}
	if *f == nil {
		var err error
		*f, err = w.fs.Open(fmt.Sprintf("%d/%s", w.id, name), mode)
		if err != nil {
			return nil, err
		}
	}
	return *f, nil
}

// ReadAll
func (w *Win) ReadAll(file string) ([]byte, error) {
	f, err := w.fid(file)
	if err != nil {
		return nil, err
	}
	f.Seek(0, 0)
	return ioutil.ReadAll(f)
}

func (w *Win) ID() int {
	return w.id
}

func (w *Win) Name(format string, args ...interface{}) error {
	name := fmt.Sprintf(format, args...)
	if err := w.Ctl("name %s", name); err != nil {
		return err
	}
	w.name = name
	return nil
}

func (w *Win) Fprintf(file, format string, args ...interface{}) error {
	f, err := w.fid(file)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, format, args...)
	_, err = f.Write(buf.Bytes())
	return err
}

func (w *Win) Read(file string, b []byte) (n int, err error) {
	f, err := w.fid(file)
	if err != nil {
		return 0, err
	}
	return f.Read(b)
}

func (w *Win) ReadAddr() (q0, q1 int, err error) {
	f, err := w.fid("addr")
	if err != nil {
		return 0, 0, err
	}
	buf := make([]byte, 40)
	n, err := f.ReadAt(buf, 0)
	if err != nil && err != io.EOF {
		return 0, 0, err
	}
	a := strings.Fields(string(buf[0:n]))
	if len(a) < 2 {
		return 0, 0, errors.New("short read from acme addr")
	}
	q0, err0 := strconv.Atoi(a[0])
	q1, err1 := strconv.Atoi(a[1])
	if err0 != nil || err1 != nil {
		return 0, 0, errors.New("invalid read from acme addr")
	}
	return q0, q1, nil
}

func (w *Win) Info() (WinInfo, error) {
	f, err := w.fid("ctl")
	if err != nil {
		return WinInfo{}, err
	}
	buf := make([]byte, 8192)
	n, err := f.ReadAt(buf, 0)
	if err != nil && err != io.EOF {
		return WinInfo{}, err
	}
	line := string(buf[:n])
	info := WinInfo{
		Size: new(WinSizeInfo),
	}
	if _, err := splitFields(line,
		&info.ID,
		&info.TagLen,
		&info.BodyLen,
		&info.IsDir,
		&info.IsModified,
		&info.Size.Width,
		&info.Size.Font,
		&info.Size.TabWidth,
	); err != nil {
		return WinInfo{}, fmt.Errorf("invalid ctl contents %q: %v", line, err)
	}
	return info, nil
}

func (w *Win) Seek(file string, offset int64, whence int) (int64, error) {
	f, err := w.fid(file)
	if err != nil {
		return 0, err
	}
	return f.Seek(offset, whence)
}

func (w *Win) Write(file string, b []byte) (n int, err error) {
	f, err := w.fid(file)
	if err != nil {
		return 0, err
	}
	return f.Write(b)
}

const eventSize = 256

// An Event represents an event originating in a particular window.
// The fields correspond to the fields in acme's event messages.
// See http://swtch.com/plan9port/man/man4/acme.html for details.
type Event struct {
	// The two event characters, indicating origin and type of action
	C1, C2 rune

	// The character addresses of the action.
	// If the original event had an empty selection (OrigQ0=OrigQ1)
	// and was accompanied by an expansion (the 2 bit is set in Flag),
	// then Q0 and Q1 will indicate the expansion rather than the
	// original event.
	Q0, Q1 int

	// The Q0 and Q1 of the original event, even if it was expanded.
	// If there was no expansion, OrigQ0=Q0 and OrigQ1=Q1.
	OrigQ0, OrigQ1 int

	// The flag bits.
	Flag int

	// The number of bytes in the optional text.
	Nb int

	// The number of characters (UTF-8 sequences) in the optional text.
	Nr int

	// The optional text itself, encoded in UTF-8.
	Text []byte

	// The chorded argument, if present (the 8 bit is set in the flag).
	Arg []byte

	// The chorded location, if present (the 8 bit is set in the flag).
	Loc []byte
}

// ReadEvent reads the next event from the window's event file.
func (w *Win) ReadEvent() (e *Event, err error) {
	defer func() {
		if v := recover(); v != nil {
			e = nil
			err = errors.New("malformed acme event: " + v.(string))
		}
	}()

	if _, err = w.fid("event"); err != nil {
		return nil, err
	}

	e = new(Event)
	w.gete(e)
	e.OrigQ0 = e.Q0
	e.OrigQ1 = e.Q1

	// expansion
	if e.Flag&2 != 0 {
		e2 := new(Event)
		w.gete(e2)
		if e.Q0 == e.Q1 {
			e2.OrigQ0 = e.Q0
			e2.OrigQ1 = e.Q1
			e2.Flag = e.Flag
			e = e2
		}
	}

	// chorded argument
	if e.Flag&8 != 0 {
		e3 := new(Event)
		e4 := new(Event)
		w.gete(e3)
		w.gete(e4)
		e.Arg = e3.Text
		e.Loc = e4.Text
	}

	return e, nil
}

func (w *Win) gete(e *Event) {
	if w.ebuf == nil {
		w.ebuf = bufio.NewReader(w.event)
	}
	e.C1 = w.getec()
	e.C2 = w.getec()
	e.Q0 = w.geten()
	e.Q1 = w.geten()
	e.Flag = w.geten()
	e.Nr = w.geten()
	if e.Nr > eventSize {
		panic("event string too long")
	}
	r := make([]rune, e.Nr)
	for i := 0; i < e.Nr; i++ {
		r[i] = w.getec()
	}
	e.Text = []byte(string(r))
	if w.getec() != '\n' {
		panic("phase error")
	}
}

func (w *Win) getec() rune {
	c, _, err := w.ebuf.ReadRune()
	if err != nil {
		panic(err.Error())
	}
	return c
}

func (w *Win) geten() int {
	var (
		c rune
		n int
	)
	for {
		c = w.getec()
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c) - '0'
	}
	if c != ' ' {
		panic("event number syntax")
	}
	return n
}

// WriteEvent writes an event back to the window's event file,
// indicating to acme that the event should be handled internally.
func (w *Win) WriteEvent(e *Event) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "%c%c%d %d \n", e.C1, e.C2, e.OrigQ0, e.OrigQ1)
	_, err := w.Write("event", buf.Bytes())
	return err
}

// EventChan returns a channel on which events can be read.
// The first call to EventChan allocates a channel and starts a
// new goroutine that loops calling ReadEvent and sending
// the result into the channel.  Subsequent calls return the
// same channel.  Clients should not call ReadEvent after calling
// EventChan.
func (w *Win) EventChan() <-chan *Event {
	if w.c == nil {
		w.c = make(chan *Event, 0)
		go w.eventReader()
	}
	return w.c
}

func (w *Win) eventReader() {
	for {
		e, err := w.ReadEvent()
		if err != nil {
			break
		}
		w.c <- e
	}
	w.c <- new(Event) // make sure event reader is done processing last event; drop might exit
	w.drop()
	close(w.c)
}

func (w *Win) drop() {
	windowsMu.Lock()
	defer windowsMu.Unlock()
	w.dropLocked()
}

func (w *Win) dropLocked() {
	if w.prev == nil && w.next == nil && windows != w {
		return
	}
	if w.prev != nil {
		w.prev.next = w.next
	} else {
		windows = w.next
	}
	if w.next != nil {
		w.next.prev = w.prev
	} else {
		last = w.prev
	}
	w.prev = nil
	w.next = nil
	if autoExit && windows == nil {
		os.Exit(0)
	}
}

var fontCache struct {
	sync.Mutex
	m map[string]*draw.Font
}

// Font returns the window's current tab width (in zeros) and font.
func (w *Win) Font() (tab int, font *draw.Font, err error) {
	ctl := make([]byte, 1000)
	w.Seek("ctl", 0, 0)
	n, err := w.Read("ctl", ctl)
	if err != nil {
		return 0, nil, err
	}
	f := strings.Fields(string(ctl[:n]))
	if len(f) < 8 {
		return 0, nil, fmt.Errorf("malformed ctl file")
	}
	tab, _ = strconv.Atoi(f[7])
	if tab == 0 {
		return 0, nil, fmt.Errorf("malformed ctl file")
	}
	name := f[6]

	fontCache.Lock()
	font = fontCache.m[name]
	fontCache.Unlock()

	if font != nil {
		return tab, font, nil
	}

	var disp *draw.Display = nil
	font, err = disp.OpenFont(name)
	if err != nil {
		return tab, nil, err
	}

	fontCache.Lock()
	if fontCache.m == nil {
		fontCache.m = make(map[string]*draw.Font)
	}
	if fontCache.m[name] != nil {
		font = fontCache.m[name]
	} else {
		fontCache.m[name] = font
	}
	fontCache.Unlock()

	return tab, font, nil
}

// Blink starts the window tag blinking and returns a function that stops it.
// When stop returns, the blinking is over and the window state is clean.
func (w *Win) Blink() (stop func()) {
	c := make(chan struct{})
	go func() {
		t := time.NewTicker(1000 * time.Millisecond)
		defer t.Stop()
		dirty := false
		for {
			select {
			case <-t.C:
				dirty = !dirty
				if dirty {
					w.Ctl("dirty")
				} else {
					w.Ctl("clean")
				}
			case <-c:
				w.Ctl("clean")
				c <- struct{}{}
				return
			}
		}
	}()
	return func() {
		c <- struct{}{}
		<-c
	}
}

// Sort sorts the lines in the current address range
// according to the comparison function.
func (w *Win) Sort(less func(x, y string) bool) error {
	q0, q1, err := w.ReadAddr()
	if err != nil {
		return err
	}
	data, err := w.ReadAll("xdata")
	if err != nil {
		return err
	}
	suffix := ""
	lines := strings.Split(string(data), "\n")
	if lines[len(lines)-1] == "" {
		suffix = "\n"
		lines = lines[:len(lines)-1]
	}
	sort.SliceStable(lines, func(i, j int) bool { return less(lines[i], lines[j]) })
	w.Addr("#%d,#%d", q0, q1)
	w.Write("data", []byte(strings.Join(lines, "\n")+suffix))
	return nil
}

// PrintTabbed prints tab-separated columnated text to body,
// replacing single tabs with runs of tabs as needed to align columns.
func (w *Win) PrintTabbed(text string) {
	tab, font, _ := w.Font()

	lines := strings.SplitAfter(text, "\n")
	var allRows [][]string
	for _, line := range lines {
		if line == "" {
			continue
		}
		line = strings.TrimSuffix(line, "\n")
		allRows = append(allRows, strings.Split(line, "\t"))
	}

	var buf bytes.Buffer
	for len(allRows) > 0 {
		if row := allRows[0]; len(row) <= 1 {
			if len(row) > 0 {
				buf.WriteString(row[0])
			}
			buf.WriteString("\n")
			allRows = allRows[1:]
			continue
		}

		i := 0
		for i < len(allRows) && len(allRows[i]) > 1 {
			i++
		}

		rows := allRows[:i]
		allRows = allRows[i:]

		var wid []int
		if font != nil {
			for _, row := range rows {
				for len(wid) < len(row) {
					wid = append(wid, 0)
				}
				for i, col := range row {
					n := font.StringWidth(col)
					if wid[i] < n {
						wid[i] = n
					}
				}
			}
		}

		for _, row := range rows {
			for i, col := range row {
				buf.WriteString(col)
				if i == len(row)-1 {
					break
				}
				if font == nil || tab == 0 {
					buf.WriteString("\t")
					continue
				}
				pos := font.StringWidth(col)
				for pos <= wid[i] {
					buf.WriteString("\t")
					pos += tab - pos%tab
				}
			}
			buf.WriteString("\n")
		}
	}

	w.Write("body", buf.Bytes())
}

// Clear clears the window body.
func (w *Win) Clear() {
	w.Addr(",")
	w.Write("data", nil)
}

type EventHandler interface {
	Execute(cmd string) bool
	Look(arg string) bool
}

func (w *Win) loadText(e *Event, h EventHandler) {
	if len(e.Text) == 0 && e.Q0 < e.Q1 {
		w.Addr("#%d,#%d", e.Q0, e.Q1)
		data, err := w.ReadAll("xdata")
		if err != nil {
			w.Err(err.Error())
		}
		e.Text = data
	}
}

func (w *Win) EventLoop(h EventHandler) {
	for e := range w.EventChan() {
		switch e.C2 {
		case 'x', 'X': // execute
			cmd := strings.TrimSpace(string(e.Text))
			if !w.execute(h, cmd) {
				w.WriteEvent(e)
			}
		case 'l', 'L': // look
			// TODO(rsc): Expand selection, especially for URLs.
			w.loadText(e, h)
			if !h.Look(string(e.Text)) {
				w.WriteEvent(e)
			}
		}
	}
}

func (w *Win) execute(h EventHandler, cmd string) bool {
	verb, arg := cmd, ""
	if i := strings.IndexAny(verb, " \t"); i >= 0 {
		verb, arg = verb[:i], strings.TrimSpace(verb[i+1:])
	}

	// Look for specific method.
	m := reflect.ValueOf(h).MethodByName("Exec" + verb)
	if !m.IsValid() {
		// Fall back to general Execute.
		return h.Execute(cmd)
	}

	// Found method.
	// Committed to handling the event.
	// All returns below should be return true.

	// Check method signature.
	t := m.Type()
	switch t.NumOut() {
	default:
		w.Errf("bad method %s: too many results", cmd)
		return true
	case 0:
		// ok
	case 1:
		if t.Out(0) != reflect.TypeOf((*error)(nil)).Elem() {
			w.Errf("bad method %s: return type %v, not error", cmd, t.Out(0))
			return true
		}
	}
	varg := reflect.ValueOf(arg)
	switch t.NumIn() {
	default:
		w.Errf("bad method %s: too many arguments", cmd)
		return true
	case 0:
		if arg != "" {
			w.Errf("%s takes no arguments", cmd)
			return true
		}
	case 1:
		if t.In(0) != varg.Type() {
			w.Errf("bad method %s: argument type %v, not string", cmd, t.In(0))
			return true
		}
	}

	args := []reflect.Value{}
	if t.NumIn() > 0 {
		args = append(args, varg)
	}
	out := m.Call(args)
	var err error
	if len(out) == 1 {
		err, _ = out[0].Interface().(error)
	}
	if err != nil {
		w.Errf("%v", err)
	}

	return true
}

func (w *Win) Selection() string {
	w.Ctl("addr=dot")
	data, err := w.ReadAll("xdata")
	if err != nil {
		w.Err(err.Error())
	}
	return string(data)
}

func (w *Win) SetErrorPrefix(p string) {
	w.errorPrefix = p
}

// Err finds or creates a window appropriate for showing errors related to w
// and then prints msg to that window.
// It adds a final newline to msg if needed.
func (w *Win) Err(msg string) {
	Err(w.errorPrefix, msg)
}

func (w *Win) Errf(format string, args ...interface{}) {
	w.Err(fmt.Sprintf(format, args...))
}

// Err finds or creates a window appropriate for showing errors related to a window titled src
// and then prints msg to that window. It adds a final newline to msg if needed.
func Err(src, msg string) {
	if !strings.HasSuffix(msg, "\n") {
		msg = msg + "\n"
	}
	prefix, _ := path.Split(src)
	if prefix == "/" || prefix == "." {
		prefix = ""
	}
	name := prefix + "+Errors"
	w1 := Show(name)
	if w1 == nil {
		var err error
		w1, err = New()
		if err != nil {
			time.Sleep(100 * time.Millisecond)
			w1, err = New()
			if err != nil {
				log.Fatalf("cannot create +Errors window")
			}
		}
		w1.Name("%s", name)
	}
	w1.Addr("$")
	w1.Ctl("dot=addr")
	w1.Fprintf("body", "%s", msg)
	w1.Addr(".,")
	w1.Ctl("dot=addr")
	w1.Ctl("show")
}

// Errf is like Err but accepts a printf-style formatting.
func Errf(src, format string, args ...interface{}) {
	Err(src, fmt.Sprintf(format, args...))
}

// splitFields parses the line into fields.
// Each element of fields must be one of *int, *string or *bool
// which are set to the respective field value.
// Boolean and numeric fields are expected to numbers formatted
// in 11 characters followed by a space.
// String fields are expected to be space terminated.
//
// It returns the rest of line after all the fields have been parsed.
func splitFields(line string, fields ...interface{}) (string, error) {
	n := 0
	for len(fields) > 0 {
		switch f := fields[0].(type) {
		case *int, *bool:
			if len(line) < 12 {
				return "", fmt.Errorf("field %d is too short", n)
			}
			if line[11] != ' ' {
				return "", fmt.Errorf("field %d doesn't terminate in a space", n)
			}
			fn, err := strconv.Atoi(strings.TrimSpace(line[:11]))
			if err != nil {
				return "", fmt.Errorf("field %d is invalid: %v", n, err)
			}
			switch f := f.(type) {
			case *int:
				*f = fn
			case *bool:
				if fn != 0 && fn != 1 {
					return "", fmt.Errorf("field %d should be either 0 or 1", n)
				}
				*f = fn != 0
			}
			line = line[12:]
		case *string:
			i := strings.IndexByte(line, ' ')
			if i == -1 {
				return "", fmt.Errorf("no space found at end of string field %d", n)
			}
			*f = line[:i]
			line = line[i+1:]
		}
		fields = fields[1:]
	}
	return line, nil
}
