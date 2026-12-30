package executor

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Outbound is the http.RoundTripper used by REST, SOAP and webhook stages:
//
//   - SSRF guard: with BlockPrivate, calls to loopback, private, link-local,
//     CGNAT and unique-local addresses are refused (checked on the resolved
//     IP at dial time, so DNS rebinding cannot get around it). Cloud
//     metadata endpoints are always refused. AllowHosts lists exceptions.
//   - Bulkhead: at most MaxPerHost concurrent calls per host, so one slow
//     dependency cannot occupy every worker.
//   - Circuit breaker per host: after Failures consecutive failures
//     (network errors or 5xx) calls fail fast for Cooldown, then a single
//     probe decides whether to close it again.
//
// State is per process, which is the usual scope for breakers.
type Outbound struct {
	BlockPrivate bool
	MaxPerHost   int
	Failures     int
	Cooldown     time.Duration
	// OnStateChange is told when a host's breaker opens or closes.
	OnStateChange func(host string, open bool)

	allowHosts map[string]bool
	allowNets  []netip.Prefix

	base, insecure *http.Transport
	mu             sync.Mutex
	hosts          map[string]*hostState
}

type hostState struct {
	sem       chan struct{}
	failures  int
	openUntil time.Time
	probing   bool
}

// ErrBlockedAddress is returned for destinations refused by the SSRF guard.
var ErrBlockedAddress = errors.New("destination address is not allowed (OUTBOUND_BLOCK_PRIVATE)")

// ErrCircuitOpen is returned while a host's breaker is open.
var ErrCircuitOpen = errors.New("circuit open")

// NewOutbound builds the transport. allow holds hostnames or CIDRs.
func NewOutbound(blockPrivate bool, allow []string, maxPerHost, failures int, cooldown time.Duration) *Outbound {
	o := &Outbound{BlockPrivate: blockPrivate, MaxPerHost: maxPerHost, Failures: failures, Cooldown: cooldown,
		allowHosts: map[string]bool{}, hosts: map[string]*hostState{}}
	for _, a := range allow {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "" {
			continue
		}
		if p, err := netip.ParsePrefix(a); err == nil {
			o.allowNets = append(o.allowNets, p)
		} else if ip, err := netip.ParseAddr(a); err == nil {
			o.allowNets = append(o.allowNets, netip.PrefixFrom(ip, ip.BitLen()))
		} else {
			o.allowHosts[a] = true
		}
	}
	mk := func(insecure bool) *http.Transport {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.DialContext = o.dial
		t.MaxIdleConnsPerHost = 64
		t.ResponseHeaderTimeout = 0 // stage timeouts come from the request context
		if insecure {
			t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // per-stage opt-in
		}
		return t
	}
	o.base, o.insecure = mk(false), mk(true)
	return o
}

// Insecure returns the same guard/bulkhead/breaker over a transport that
// skips TLS verification (stage option insecure_skip_verify).
func (o *Outbound) Insecure() http.RoundTripper { return roundTripper{o, o.insecure} }

func (o *Outbound) RoundTrip(r *http.Request) (*http.Response, error) {
	return o.roundTrip(r, o.base)
}

type roundTripper struct {
	o *Outbound
	t *http.Transport
}

func (rt roundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return rt.o.roundTrip(r, rt.t)
}

func (o *Outbound) state(host string) *hostState {
	o.mu.Lock()
	defer o.mu.Unlock()
	h := o.hosts[host]
	if h == nil {
		h = &hostState{}
		if o.MaxPerHost > 0 {
			h.sem = make(chan struct{}, o.MaxPerHost)
		}
		o.hosts[host] = h
	}
	return h
}

func (o *Outbound) roundTrip(r *http.Request, t *http.Transport) (*http.Response, error) {
	host := strings.ToLower(r.URL.Host)
	h := o.state(host)

	// breaker: fail fast while open; let one probe through after the cooldown
	if o.Failures > 0 {
		o.mu.Lock()
		now := time.Now()
		if now.Before(h.openUntil) {
			wait := h.openUntil.Sub(now).Round(time.Second)
			o.mu.Unlock()
			return nil, fmt.Errorf("%w for %s after %d consecutive failures (retry in %s)", ErrCircuitOpen, host, o.Failures, wait)
		}
		if !h.openUntil.IsZero() { // half-open
			if h.probing {
				o.mu.Unlock()
				return nil, fmt.Errorf("%w for %s (a probe call is in flight)", ErrCircuitOpen, host)
			}
			h.probing = true
		}
		o.mu.Unlock()
	}

	// bulkhead
	if h.sem != nil {
		select {
		case h.sem <- struct{}{}:
			defer func() { <-h.sem }()
		case <-r.Context().Done():
			o.record(host, h, false, true)
			return nil, fmt.Errorf("waiting for a free connection slot to %s (OUTBOUND_MAX_PER_HOST=%d): %w", host, o.MaxPerHost, r.Context().Err())
		}
	}

	resp, err := t.RoundTrip(r)
	failed := err != nil || resp.StatusCode >= 500
	if errors.Is(err, ErrBlockedAddress) {
		failed = false // configuration, not an outage
	}
	o.record(host, h, failed, false)
	return resp, err
}

func (o *Outbound) record(host string, h *hostState, failed, neutral bool) {
	if o.Failures <= 0 {
		return
	}
	o.mu.Lock()
	wasProbe := h.probing
	h.probing = false
	var notify *bool
	switch {
	case neutral:
	case failed:
		h.failures++
		if wasProbe || h.failures >= o.Failures {
			if h.openUntil.IsZero() || wasProbe {
				t := true
				notify = &t
			}
			h.openUntil = time.Now().Add(o.Cooldown)
		}
	default:
		if !h.openUntil.IsZero() {
			f := false
			notify = &f
		}
		h.failures, h.openUntil = 0, time.Time{}
	}
	cb := o.OnStateChange
	o.mu.Unlock()
	if notify != nil && cb != nil {
		cb(host, *notify)
	}
}

// BreakerStates lists hosts whose breaker is currently open (for health/UI).
func (o *Outbound) BreakerStates() map[string]time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := map[string]time.Time{}
	for host, h := range o.hosts {
		if time.Now().Before(h.openUntil) {
			out[host] = h.openUntil
		}
	}
	return out
}

// ---- SSRF guard

var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("169.254.169.254"), // AWS, GCP, Azure, OpenStack
	netip.MustParseAddr("fd00:ec2::254"),   // AWS IPv6
	netip.MustParseAddr("100.100.100.200"), // Alibaba
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func (o *Outbound) allowedHost(host string) bool { return o.allowHosts[strings.ToLower(host)] }

func (o *Outbound) allowedIP(ip netip.Addr) bool {
	for _, p := range o.allowNets {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// blocked reports whether ip may not be called.
func (o *Outbound) blocked(ip netip.Addr) bool {
	ip = ip.Unmap()
	if o.allowedIP(ip) {
		return false
	}
	for _, m := range metadataAddrs {
		if ip == m {
			return true
		}
	}
	if !o.BlockPrivate {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() || cgnat.Contains(ip)
}

var dialer = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}

// dial resolves the host itself and connects to a vetted IP, so the address
// that is checked is the address that is used.
func (o *Outbound) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if o.allowedHost(host) {
		return dialer.DialContext(ctx, network, addr)
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		res, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		ips = res
	}
	var lastErr error
	for _, ip := range ips {
		if o.blocked(ip) {
			lastErr = fmt.Errorf("%w: %s resolves to %s", ErrBlockedAddress, host, ip)
			continue
		}
		c, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no addresses for %s", host)
	}
	return nil, lastErr
}
