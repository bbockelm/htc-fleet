package server

import (
	"container/list"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/bbockelm/htc-zygote/internal/fleetd/secret"
	"github.com/bbockelm/htc-zygote/internal/fleetd/store"
	"github.com/bbockelm/htc-zygote/internal/fleetd/webui"
)

// withHeaders sets the security headers of every response. The web interface
// replaces the policy for its pages.
func withHeaders(https bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", webui.Policy)
		h.Set("X-Frame-Options", "DENY")
		// The code of a machine travels in the URL, so no other origin is sent
		// a Referer.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		if https {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

func isTrusted(a netip.Addr, proxies []netip.Prefix) bool {
	for _, p := range proxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// clientIP is the address a request is counted against. When the connection
// comes from a trusted proxy, it is the nearest X-Forwarded-For hop that is
// not itself one.
func clientIP(r *http.Request, proxies []netip.Prefix) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	client := peer.WithZone("").Unmap()
	if !isTrusted(client, proxies) {
		return client.String()
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		client = a.WithZone("").Unmap()
		if !isTrusted(client, proxies) {
			break
		}
	}
	return client.String()
}

func (s *Server) clientIP(r *http.Request) string { return clientIP(r, s.cfg.Proxies()) }

// limiter is a token bucket for each key, such as a client's network.
type limiter struct {
	limit rate.Limit
	burst int
	now   func() time.Time

	mu      sync.Mutex
	buckets map[string]*list.Element
	lru     *list.List // of *bucket, least recently used first
}

type bucket struct {
	key string
	l   *rate.Limiter
}

// maxBuckets bounds a limiter's memory. Past it, the least recently used
// bucket is forgotten.
const maxBuckets = 20000

func newLimiter(perMinute, burst int, now func() time.Time) *limiter {
	return &limiter{limit: rate.Limit(float64(perMinute) / 60), burst: burst, now: now,
		buckets: map[string]*list.Element{}, lru: list.New()}
}

// limiterKey is what an address is counted as: itself for IPv4, its /64 for
// IPv6, since one machine commonly holds all of a /64.
func limiterKey(s string) string {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return s
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	p, err := a.Prefix(64)
	if err != nil {
		return s
	}
	return p.String()
}

func (l *limiter) bucket(key string) *rate.Limiter {
	key = limiterKey(key)
	if el := l.buckets[key]; el != nil {
		l.lru.MoveToBack(el)
		return el.Value.(*bucket).l
	}
	for l.lru.Len() >= maxBuckets {
		oldest := l.lru.Front()
		l.lru.Remove(oldest)
		delete(l.buckets, oldest.Value.(*bucket).key)
	}
	b := &bucket{key: key, l: rate.NewLimiter(l.limit, l.burst)}
	l.buckets[key] = l.lru.PushBack(b)
	return b.l
}

// allow takes a token, and reports whether there was one.
func (l *limiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bucket(key).AllowN(l.now(), 1)
}

// blocked reports whether no token is left, without taking one.
func (l *limiter) blocked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bucket(key).TokensAt(l.now()) < 1
}

// safeNext reports whether next is a path on this site: not a form that a
// browser might read as another host.
func safeNext(next string) bool {
	if next == "" || len(next) > 2048 || next[0] != '/' || strings.HasPrefix(next, "//") {
		return false
	}
	for _, c := range next {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	u, err := url.Parse(next)
	return err == nil && u.Scheme == "" && u.Host == "" && u.User == nil
}

// csrfHeader carries the session's token with every change.
const csrfHeader = "X-CSRF-Token"

// fromThisSite reports whether a state-changing request was made by this
// site's own pages: its origin, its type (which another site cannot send
// without asking first), and the session's token must all be right.
func fromThisSite(r *http.Request, origin string, sess *store.Session) bool {
	if o := r.Header.Get("Origin"); o != "" && o != origin {
		return false
	}
	if f := r.Header.Get("Sec-Fetch-Site"); f != "" && f != "same-origin" {
		return false
	}
	tok := r.Header.Get(csrfHeader)
	return tok != "" && secret.Equal(tok, sess.CSRF)
}

// wait returns how long until a key has a token again, or 0.
func (l *limiter) wait(key string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t := l.bucket(key).TokensAt(l.now()); t < 1 {
		return time.Duration((1 - t) / float64(l.limit) * float64(time.Second))
	}
	return 0
}

// take takes n tokens, whether or not there are that many. What is missing
// has to come in before allow or wait says yes again.
func (l *limiter) take(key string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for b := l.bucket(key); n > 0; n -= l.burst {
		b.ReserveN(l.now(), min(n, l.burst))
	}
}
