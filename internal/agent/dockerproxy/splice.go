package dockerproxy

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// forward sends the request on to Docker and its answer back. It returns
// whether the client's connection now belongs to a splice.
// done is called once the connection is closed, by the splice if it takes
// the connection.
func (s *Server) forward(c *net.UnixConn, br *bufio.Reader, req *http.Request, f *forwarding, done func()) bool {
	conn, err := (&net.Dialer{Timeout: dialLimit}).DialContext(req.Context(), "unix", s.m.upstream)
	if err != nil {
		s.m.Recheck()
		writeError(c, http.StatusBadGateway, "htc-zygote: Docker cannot be reached")
		return false
	}
	up := conn.(*net.UnixConn)
	prefix, _ := splitVersion(req.URL.Path)
	if f.version != "" {
		prefix = f.version
	}
	out := &http.Request{
		Method: req.Method, URL: &url.URL{Path: prefix + f.path, RawQuery: f.query.Encode()},
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}, Host: "docker",
	}
	for _, k := range []string{"Content-Type", "User-Agent", "Accept"} {
		if v := req.Header.Values(k); len(v) > 0 {
			out.Header[k] = v
		}
	}
	body := &recording{r: f.body}
	if f.body != nil {
		out.Body, out.ContentLength = io.NopCloser(body), -1
		if sr, ok := f.body.(*strings.Reader); ok {
			out.ContentLength = int64(sr.Len())
		}
	}
	// One request for each connection to Docker: the proxy passes on
	// nothing else that the client sends on it, unless Docker takes the
	// connection over for a stream.
	out.Close = true
	if f.mode == takeover && len(req.Header.Values("Upgrade")) > 0 {
		out.Header.Set("Connection", "Upgrade")
		out.Header.Set("Upgrade", "tcp")
	}
	if err := out.Write(up); err != nil {
		_ = up.Close()
		if body.err != nil {
			err = body.err // net/http does not wrap it so that errors.As finds it
		}
		if r, ok := isRefusal(err); ok {
			s.refused(req, r)
			writeError(c, http.StatusForbidden, "htc-zygote: "+r.why)
		} else {
			writeError(c, http.StatusBadGateway, "htc-zygote: Docker did not take the request")
		}
		return false
	}
	ubr := bufio.NewReader(up)
	resp, err := http.ReadResponse(ubr, out) //nolint:bodyclose // the connection is closed, or spliced and closed there
	if err != nil {
		_ = up.Close()
		writeError(c, http.StatusBadGateway, "htc-zygote: Docker did not answer")
		return false
	}
	if f.mode == filtered && resp.StatusCode == http.StatusOK {
		defer func() { _ = up.Close() }()
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
		if err == nil {
			data, err = f.filter(data)
		}
		var nf *notFound
		switch {
		case errors.As(err, &nf):
			writeError(c, http.StatusNotFound, nf.Error())
		case err != nil:
			writeError(c, http.StatusBadGateway, "htc-zygote: Docker's answer cannot be read")
		default:
			_, _ = fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(data), data)
		}
		return false
	}
	duplex := f.mode == takeover && takenOver(resp)
	if f.header != nil {
		f.header(resp.Header)
	}
	w := bufio.NewWriter(c)
	writeHead(w, resp, duplex)
	if err := w.Flush(); err != nil {
		_ = up.Close()
		return false
	}
	sp := &splice{m: s.m, client: c, upstream: up, duplex: duplex, done: done}
	return sp.start(br, ubr)
}

// takenOver reports whether Docker took the connection over for a stream
// both ways, as it does for attach and for the start of a command once it
// has checked the request: with 101, or 200 and the type of a stream, and no
// length. Any other answer is the whole of what Docker does with the
// connection.
func takenOver(resp *http.Response) bool {
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return true
	}
	kind, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	kind = strings.TrimSpace(kind)
	return resp.StatusCode == http.StatusOK && resp.ContentLength < 0 && len(resp.TransferEncoding) == 0 &&
		(kind == "application/vnd.docker.raw-stream" || kind == "application/vnd.docker.multiplexed-stream")
}

// recording keeps the first error of a reader other than its end.
type recording struct {
	r   io.Reader
	err error
}

func (r *recording) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && r.err == nil {
		r.err = err
	}
	return n, err
}

// writeHead writes the status and headers of Docker's answer as they came,
// so that the body after them can follow as it is.
func writeHead(w *bufio.Writer, resp *http.Response, duplex bool) {
	_, _ = fmt.Fprintf(w, "HTTP/%d.%d %s\r\n", resp.ProtoMajor, resp.ProtoMinor, resp.Status)
	h := resp.Header.Clone()
	if !duplex {
		h.Set("Connection", "close")
	}
	if len(resp.TransferEncoding) > 0 {
		h.Set("Transfer-Encoding", strings.Join(resp.TransferEncoding, ", "))
	}
	_ = h.Write(w)
	_, _ = w.WriteString("\r\n")
}

// splice copies the rest of a connection's bytes as they are: from Docker to
// the client and, in duplex, from the client to Docker. Without duplex the
// client only waits, and its leaving ends the splice.
type splice struct {
	m                *Manager
	client, upstream *net.UnixConn
	duplex           bool
	done             func() // called once both are closed, if set

	stopping atomic.Bool
	wg       sync.WaitGroup
	mu       sync.Mutex
	down     bool // from Docker to the client: still open
	up       bool // from the client: still open
	broken   bool
	closed   bool
}

// start sends on what has been read ahead, and starts the copying. It returns
// false, having closed both, if that fails.
func (sp *splice) start(fromClient, fromDocker *bufio.Reader) bool {
	if err := drain(sp.client, fromDocker); err != nil {
		sp.closeAll()
		return false
	}
	if sp.duplex {
		if err := drain(sp.upstream, fromClient); err != nil {
			sp.closeAll()
			return false
		}
	}
	sp.run(true, true)
	return true
}

// run starts the copying in the directions given.
func (sp *splice) run(down, up bool) {
	sp.down, sp.up = down, up
	sp.m.mu.Lock()
	closed := sp.m.closed
	if !closed {
		sp.m.splices[sp] = true
	}
	sp.m.mu.Unlock()
	if closed {
		sp.closeAll()
		return
	}
	if down {
		sp.wg.Go(func() { sp.pump(sp.client, sp.upstream, true) })
	}
	if up {
		sp.wg.Go(func() { sp.pump(sp.upstream, sp.client, false) })
	}
	go func() {
		sp.wg.Wait()
		if !sp.stopping.Load() {
			sp.closeAll()
		}
	}()
}

func drain(dst net.Conn, br *bufio.Reader) error {
	if n := br.Buffered(); n > 0 {
		data, _ := br.Peek(n)
		if _, err := dst.Write(data); err != nil {
			return err
		}
	}
	return nil
}

// pump copies one direction until its end, a failure, or a stop.
func (sp *splice) pump(dst, src *net.UnixConn, down bool) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 && (down || sp.duplex) {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				sp.fail()
				return
			}
		}
		if err == nil {
			continue
		}
		if sp.stopping.Load() && errors.Is(err, os.ErrDeadlineExceeded) {
			return // where the next owner takes over
		}
		if !errors.Is(err, io.EOF) || !sp.duplex {
			// Without duplex, the answer is whole or its client went away.
			sp.fail()
			return
		}
		_ = dst.CloseWrite()
		sp.mu.Lock()
		if down {
			sp.down = false
		} else {
			sp.up = false
		}
		sp.mu.Unlock()
		return
	}
}

// fail ends both directions.
func (sp *splice) fail() {
	sp.mu.Lock()
	sp.broken = true
	sp.mu.Unlock()
	_ = sp.client.Close()
	_ = sp.upstream.Close()
}

func (sp *splice) closeAll() {
	sp.mu.Lock()
	already := sp.closed
	sp.closed = true
	sp.mu.Unlock()
	if !already {
		_ = sp.client.Close()
		_ = sp.upstream.Close()
		if sp.done != nil {
			sp.done()
		}
	}
	sp.m.mu.Lock()
	delete(sp.m.splices, sp)
	sp.m.mu.Unlock()
}

// pause stops the copying where it can be taken over: between one read and
// the next. It reports whether the splice can go on, and in which directions.
func (sp *splice) pause(limit time.Duration) (down, up, ok bool) {
	sp.stopping.Store(true)
	now := time.Now()
	for _, c := range []*net.UnixConn{sp.client, sp.upstream} {
		_ = c.SetReadDeadline(now)
		_ = c.SetWriteDeadline(now.Add(limit))
	}
	sp.wg.Wait()
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.down, sp.up, !sp.broken && !sp.closed && (sp.down || sp.up)
}
