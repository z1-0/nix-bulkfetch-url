package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	kib = 1024
	mib = kib * 1024
	gib = mib * 1024
)

type workerState struct {
	mu         sync.Mutex
	url        string
	downloaded int64
	total      int64
	err        string
	retry      string
}

func (ws *workerState) start(url string) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.url = url
	ws.downloaded = 0
	ws.total = 0
	ws.err = ""
	ws.retry = ""
}

func (ws *workerState) update(downloaded, total int64) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.downloaded = downloaded
	if total > 0 {
		ws.total = total
	}
}

func (ws *workerState) fail(reason string) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.err = reason
}

func (ws *workerState) retrying(delay time.Duration, attempt, totalTries int) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.retry = fmt.Sprintf("retry %d/%d in %s", attempt, totalTries-1, delay.Round(time.Millisecond))
}

func (ws *workerState) clearRetry() {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.retry = ""
}

func (ws *workerState) snapshot() workerState {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return workerState{
		url:        ws.url,
		downloaded: ws.downloaded,
		total:      ws.total,
		err:        ws.err,
		retry:      ws.retry,
	}
}

type progressDisplay struct {
	workers     []*workerState
	slotsExited []bool
	exitMu      sync.Mutex
	completed   atomic.Int64
	total       int64
	tty         bool
	rows        int
	stopCh      chan struct{}
	doneCh      chan struct{}
	w           io.Writer
	width       int
	started     bool
}

const maxDisplaySlots = 16

func newProgressDisplay(numWorkers, numURLs int) *progressDisplay {
	workers := numWorkers
	if workers < 1 {
		workers = 1
	}

	ws := make([]*workerState, workers)
	for i := range ws {
		ws[i] = &workerState{}
	}

	visible := workers
	if visible > maxDisplaySlots {
		visible = maxDisplaySlots
	}
	if numURLs < visible {
		visible = numURLs
	}
	if visible < 1 {
		visible = 1
	}
	rows := (visible + 1) / 2
	fi, err := os.Stderr.Stat()
	tty := err == nil && (fi.Mode()&os.ModeCharDevice) != 0
	return &progressDisplay{
		workers:     ws,
		slotsExited: make([]bool, len(ws)),
		total:       int64(numURLs),
		tty:         tty,
		rows:        rows,
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
		w:           os.Stderr,
		width:       termWidth(),
	}
}

func termWidth() int {
	if w, _, err := termSize(os.Stderr.Fd()); err == nil && w > 0 {
		return w
	}
	return 80
}

func formatBytes(n int64) string {
	if n < kib {
		return strconv.FormatInt(n, 10) + " B"
	}
	f := float64(n)
	switch {
	case f < mib:
		return fmt.Sprintf("%.1f KiB", f/kib)
	case f < gib:
		return fmt.Sprintf("%.1f MiB", f/mib)
	default:
		return fmt.Sprintf("%.1f GiB", f/gib)
	}
}

func formatProgress(downloaded, total int64) string {
	if total > 0 {
		return "[" + formatBytes(downloaded) + "/" + formatBytes(total) + "]"
	}
	return "[" + formatBytes(downloaded) + "]"
}

func colorizeProgress(prog string) string {
	if len(prog) < 3 {
		return prog
	}
	inner := prog[1 : len(prog)-1]
	if slash := strings.IndexByte(inner, '/'); slash >= 0 {
		x1 := inner[:slash]
		x2 := inner[slash:]
		return "\033[32m[" + x1 + "\033[0m" + x2 + "\033[32m]\033[0m"
	}
	return "\033[32m[" + inner + "]\033[0m"
}

func truncateVisible(s string, width int) string {
	if width <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= width {
		return s
	}
	if width <= 3 {
		return string(runes[:width])
	}
	return string(runes[:width-3]) + "..."
}

const failTag = "[FAIL]"

func formatWorkerLine(ws *workerState, halfWidth int) string {
	s := ws.snapshot()
	if s.err != "" {
		visible := truncateVisible(failTag+" "+s.err, halfWidth)

		tagLen := min(len([]rune(failTag)), len([]rune(visible)))
		runes := []rune(visible)
		return "\033[31m" + string(runes[:tagLen]) + "\033[0m" + string(runes[tagLen:])
	}
	if s.url == "" {
		return ""
	}
	if s.retry != "" {
		visible := truncateVisible(s.retry+" "+s.url, halfWidth)
		return "\033[33m" + visible + "\033[0m"
	}
	prog := formatProgress(s.downloaded, s.total)
	visible := truncateVisible(prog+" "+s.url, halfWidth)
	progLen := len([]rune(prog))
	if progLen > len([]rune(visible)) {
		progLen = len([]rune(visible))
	}
	runes := []rune(visible)
	return colorizeProgress(string(runes[:progLen])) + string(runes[progLen:])
}

func visibleLen(s string) int {
	var n int
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		if runes[i] == '\033' {
			for i < len(runes) && runes[i] != 'm' {
				i++
			}
			continue
		}
		n++
	}
	return n
}

func (pd *progressDisplay) markExited(slot int) {
	pd.exitMu.Lock()
	pd.slotsExited[slot] = true
	pd.exitMu.Unlock()
}

func (pd *progressDisplay) start(ctx context.Context) {
	if !pd.tty || pd.rows == 0 {
		return
	}
	pd.allocateLines()
	go pd.renderLoop(ctx)
}

func (pd *progressDisplay) allocateLines() {
	for i := 0; i < pd.rows+2; i++ {
		fmt.Fprintln(pd.w)
	}
	fmt.Fprintf(pd.w, "\033[%dA", pd.rows+2)
}

func (pd *progressDisplay) renderLoop(ctx context.Context) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	pd.render()
	for {
		select {
		case <-ctx.Done():
			close(pd.doneCh)
			return
		case <-pd.stopCh:
			pd.renderFinal()
			close(pd.doneCh)
			return
		case <-ticker.C:
			pd.render()
		}
	}
}

func (pd *progressDisplay) render() {
	if !pd.tty || pd.rows == 0 {
		return
	}
	colWidth := (pd.width - 1) / 2
	if colWidth < 5 {
		colWidth = 5
	}

	active := make([]*workerState, 0, len(pd.workers))
	pd.exitMu.Lock()
	for i, w := range pd.workers {
		if !pd.slotsExited[i] {
			active = append(active, w)
		}
	}
	pd.exitMu.Unlock()

	if len(active) > maxDisplaySlots {
		active = active[:maxDisplaySlots]
	}
	activeRows := (len(active) + 1) / 2

	var b strings.Builder
	b.Grow(pd.width * (pd.rows + 1))
	if pd.started {
		b.WriteString(fmt.Sprintf("\033[%dA", pd.rows+1))
	}
	pd.started = true
	for r := 0; r < pd.rows; r++ {
		b.WriteString("\r\033[K")
		if r < activeRows {
			left := formatWorkerLine(active[r*2], colWidth)
			if r*2+1 < len(active) {
				right := formatWorkerLine(active[r*2+1], colWidth)
				leftVis := visibleLen(left)
				if leftVis > colWidth {
					leftVis = colWidth
				}
				gap := colWidth + 1 - leftVis
				if gap < 1 {
					gap = 1
				}
				b.WriteString(left)
				b.WriteString(strings.Repeat(" ", gap))
				b.WriteString(right)
			} else {
				b.WriteString(left)
			}
		}
		if r < pd.rows-1 {
			b.WriteString("\n")
		}
	}
	b.WriteString("\n\n\r\033[K")
	c := pd.completed.Load()
	b.WriteString(fmt.Sprintf("\033[32m[%d/%d]\033[0m", c, pd.total))
	pd.w.Write([]byte(b.String()))
}

func (pd *progressDisplay) renderFinal() {
	if !pd.tty || pd.rows == 0 {
		return
	}

	for r := 0; r < pd.rows+1; r++ {
		fmt.Fprintf(pd.w, "\033[A\r\033[K")
	}
	fmt.Fprintf(pd.w, "\r\033[K")
	c := pd.total
	if cVal := pd.completed.Load(); cVal > 0 {
		c = cVal
	}
	fmt.Fprintf(pd.w, "\r\033[32m[%d/%d]\033[0m done\n\n\033[J", c, pd.total)
}

func (pd *progressDisplay) stop() {
	if !pd.tty || pd.rows == 0 {
		return
	}
	close(pd.stopCh)
	<-pd.doneCh
}

type progressFunc func(downloaded, total int64)

type throttleReader struct {
	ctx     context.Context
	r       io.Reader
	rate    int64
	start   time.Time
	read    int64
	limited bool
	guard   *stallGuard
}

func newThrottleReader(ctx context.Context, r io.Reader, kbPerSecond int, guard *stallGuard) io.Reader {
	if kbPerSecond <= 0 {
		return r
	}
	return &throttleReader{
		ctx:     ctx,
		r:       r,
		rate:    int64(kbPerSecond) * 1024,
		limited: true,
		guard:   guard,
	}
}

func (t *throttleReader) Read(p []byte) (int, error) {
	if !t.limited {
		return t.r.Read(p)
	}
	if t.start.IsZero() {
		t.start = time.Now()
	}

	n, err := t.r.Read(p)
	t.read += int64(n)

	due := time.Duration(float64(t.read) / float64(t.rate) * float64(time.Second))
	wait := due - time.Since(t.start)
	if wait <= 0 {
		return n, err
	}

	if t.guard != nil {
		t.guard.pause()
		defer t.guard.resume()
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-t.ctx.Done():
		return n, t.ctx.Err()
	case <-timer.C:
		return n, err
	}
}

type progressReader struct {
	r          io.Reader
	onProgress func(downloaded, total int64)
	base       int64
	downloaded int64
	total      int64
	readErr    error
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.r.Read(p)
	if n > 0 {
		pr.downloaded += int64(n)
		if pr.onProgress != nil {
			pr.onProgress(pr.base+pr.downloaded, pr.total)
		}
	}
	if err != nil && err != io.EOF {
		pr.readErr = err
	}
	return n, err
}

var termSize = func(fd uintptr) (int, int, error) {
	var ws struct{ Row, Col, Xpixel, Ypixel uint16 }
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		fd,
		uintptr(syscall.TIOCGWINSZ),
		uintptr(unsafe.Pointer(&ws)),
	)
	if errno != 0 {
		return 0, 0, errno
	}
	return int(ws.Col), int(ws.Row), nil
}
