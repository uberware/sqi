// SPDX-License-Identifier: AGPL-3.0-or-later

// Package discovery provides mDNS-based sqi-server discovery for sqi-worker.
//
// At startup the worker needs the NATS URL of a running sqi-server. When an
// explicit URL is configured it is used directly. When no URL is configured
// and mDNS is enabled, [Browse] scans the local network for "_sqi._tcp"
// services — the same service type that sqi-server's internal/discovery
// package advertises — and returns the first discovered server's NATS URL.
//
// TXT record format advertised by sqi-server:
//
//	id=<instance-id>   unique per process
//	http=<http-port>   REST + WebSocket API port
//	nats_url=<url>     broker URL for worker connections (nats:// or tls://)
//	host=<hostname>    advertising host's reported name
//	version=<version>  server build version
//
// The browser uses nats_url as advertised. The URL's scheme carries TLS, so
// there is no separate TLS record for the broker, and a server that does not
// advertise nats_url is not usable: there is no fallback.
package discovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/libp2p/zeroconf/v2"

	"github.com/uberware/sqi/internal/discovery"
	"github.com/uberware/sqi/internal/redact"
)

const (
	// serviceType is the DNS-SD service type advertised by sqi-server.
	// Must match internal/discovery.serviceType on the server side.
	serviceType = "_sqi._tcp"

	// domain is the standard mDNS multicast domain.
	domain = "local."

	// hostLookupTimeout bounds the check in resolveHost. It is short: a name
	// that needs longer than this is not one a worker should wait on at every
	// boot, and the advertised IP is available as a fallback.
	hostLookupTimeout = 2 * time.Second
)

// Result holds the information extracted from a discovered sqi-server
// mDNS announcement.
type Result struct {
	// NATSURL is a ready-to-use NATS connection URL, e.g. "nats://host:4222".
	NATSURL string

	// InstanceName is the DNS-SD service instance name of the discovered server.
	InstanceName string

	// InstanceID is the unique process ID extracted from the "id" TXT record.
	InstanceID string

	// Version is the server build version from the "version" TXT record.
	Version string

	// NATSTLS reports whether the discovered server's broker requires TLS:
	// true exactly when the advertised nats_url has the tls scheme. An
	// explicit URL discovers nothing and leaves this false.
	//
	// This is an input to nats.tls_enabled's "auto" mode: it is the one signal
	// that can tell a worker the broker needs TLS without the operator having
	// configured anything locally.
	NATSTLS bool

	// ipHost is the IP address the advertisement carried, kept so a hostname
	// that does not resolve on this host can still be reached. Unexported:
	// callers want NATSURL, not the decision behind it.
	ipHost string

	// srvHost is the host the SRV record named. Only a broker URL naming that
	// host is a candidate for the ipHost fallback: any other host was chosen
	// by the operator (advertise_url) and is used as given.
	srvHost string

	// HTTPTLS reports whether the discovered server's REST API is
	// TLS-terminated, from the "tls" TXT record. Enrollment does not use a
	// discovered URL (nats.server_url is always explicit), so this is used to
	// warn about an http:// server_url pointed at an https:// server rather
	// than to rewrite anything.
	HTTPTLS bool
}

// ErrDiscoveryTimeout is returned by [Browse] when the timeout expires with
// no server found and mDNS is enabled.
var ErrDiscoveryTimeout = errors.New("discovery: mDNS browse timed out with no sqi-server found")

// ErrDiscoveryDisabled is returned by [Browse] when mDNS is disabled and no
// explicit NATS URL was provided. Callers should surface a clear message.
var ErrDiscoveryDisabled = errors.New("discovery: mDNS is disabled and no explicit NATS URL is configured")

// Browse scans the local network for "_sqi._tcp" mDNS services and returns
// the first discovered server's connection details.
//
// Browse blocks until:
//   - a server is found (returns the [Result] immediately), or
//   - timeout elapses (returns [ErrDiscoveryTimeout]), or
//   - ctx is canceled (returns ctx.Err()).
//
// The timeout parameter should come from [workerconfig.DiscoveryConfig.MDNSTimeout]
// (default 5 s). Pass a zero timeout to use a 5 s default.
func Browse(ctx context.Context, timeout time.Duration, logger *slog.Logger) (Result, error) {
	return browseService(ctx, serviceType, timeout, logger)
}

// browseService is [Browse] with the DNS-SD service type as a parameter.
// Production code always browses serviceType; tests exercise the timeout path
// with a service type nothing advertises, so a sqi-server legitimately running
// on the developer's network cannot satisfy the browse and mask the timeout.
func browseService(ctx context.Context, service string, timeout time.Duration, logger *slog.Logger) (Result, error) {
	if timeout <= 0 {
		// The configured default lives in
		// workerconfig.DiscoveryConfig.MDNSTimeout (5 s). This guard covers
		// callers that invoke Browse directly with a zero timeout.
		timeout = 5 * time.Second
	}

	logger.InfoContext(
		ctx, "discovery: starting mDNS browse",
		slog.String("service", service),
		slog.Duration("timeout", timeout),
	)

	browseCtx, cancelBrowse := context.WithTimeout(ctx, timeout)
	defer cancelBrowse()

	b := startBrowse(browseCtx, service)
	defer b.stop(cancelBrowse)

	for {
		select {
		case entry, ok := <-b.entries:
			if !ok {
				// zeroconf closes entries when the browse ends, which is also
				// when the caller's context ends.
				<-b.done
				return Result{}, b.ended(ctx, service)
			}
			result, err := entryToResult(entry)
			if err != nil {
				logger.WarnContext(
					ctx, "discovery: skipping malformed mDNS entry",
					slog.String("instance", entry.Instance),
					slog.Any("error", err),
				)
				continue
			}
			// The advertised hostname is only useful if this host can resolve
			// it; fall back to the advertised IP when it cannot.
			result = resolveHost(ctx, result, logger)
			logger.InfoContext(
				ctx, "discovery: found sqi-server via mDNS",
				slog.String("instance", result.InstanceName),
				slog.String("nats_url", redact.URL(result.NATSURL)),
				slog.String("version", result.Version),
				slog.String("server_id", result.InstanceID),
			)
			return result, nil

		case <-b.done:
			// The browse returned with entries still open: it failed before
			// it started, typically because it could not join the multicast
			// groups.
			return Result{}, b.ended(ctx, service)

		case <-browseCtx.Done():
			// browseCtx fires for both our internal timeout and an external
			// cancellation/deadline on ctx. Check ctx.Err() to distinguish:
			// non-nil means the caller canceled or hit its own deadline, so
			// propagate that error rather than returning ErrDiscoveryTimeout.
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			logger.WarnContext(
				ctx, "discovery: mDNS browse timed out — no sqi-server found on local network",
				slog.Duration("timeout", timeout),
			)
			return Result{}, ErrDiscoveryTimeout
		}
	}
}

// browse is one zeroconf.Browse running in its own goroutine.
//
// zeroconf.Browse blocks until its context ends, and its receive loop sends on
// entries without a select, so a loop stuck on a full channel never sees the
// cancel. [browse.stop] therefore keeps reading entries until Browse returns.
// zeroconf closes entries itself; closing it here would panic.
type browse struct {
	entries chan *zeroconf.ServiceEntry
	done    chan struct{} // closed when Browse has returned
	err     error         // Browse's result; read only after done is closed
}

func startBrowse(ctx context.Context, service string) *browse {
	b := &browse{
		entries: make(chan *zeroconf.ServiceEntry, 8),
		done:    make(chan struct{}),
	}
	go func() {
		defer close(b.done)
		b.err = zeroconf.Browse(ctx, service, domain, b.entries)
	}()
	return b
}

// stop cancels the browse and waits for it to return, discarding any entries
// it still delivers.
func (b *browse) stop(cancel context.CancelFunc) {
	cancel()
	entries := b.entries
	for {
		select {
		case _, ok := <-entries:
			if !ok {
				entries = nil // closed: stop selecting on it
			}
		case <-b.done:
			return
		}
	}
}

// ended is the error for a browse that returned without finding a server. It
// must be called only after b.done is closed. The caller's own cancellation or
// deadline wins over ErrDiscoveryTimeout so callers can detect
// context.Canceled and context.DeadlineExceeded.
func (b *browse) ended(ctx context.Context, service string) error {
	if b.err != nil {
		return fmt.Errorf("discovery: browse %s: %w", service, b.err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return ErrDiscoveryTimeout
}

// entryToResult converts a raw zeroconf ServiceEntry into a [Result].
// It returns an error if the entry advertises no usable nats_url TXT record.
func entryToResult(entry *zeroconf.ServiceEntry) (Result, error) {
	txt := parseTXTRecords(entry.Text)

	natsURL := txt[discovery.NATSURLKey]
	if natsURL == "" {
		return Result{}, errors.New("server advertises no broker URL")
	}
	u, err := discovery.CheckNATSURL(natsURL)
	if err != nil {
		return Result{}, fmt.Errorf("invalid nats_url %q in mDNS TXT record: %w", redact.URL(natsURL), err)
	}

	return Result{
		NATSURL: natsURL,
		NATSTLS: u.Scheme == "tls",
		// Keep the advertised IP even when a hostname is present. mDNS gives
		// us both, and the hostname is only useful to a host that can resolve
		// it — see resolveHost.
		ipHost: advertisedIP(entry),
		// Strip the trailing dot from the mDNS hostname
		// ("myhost.local." → "myhost.local").
		srvHost:      strings.TrimSuffix(entry.HostName, "."),
		InstanceName: entry.Instance,
		InstanceID:   txt["id"],
		Version:      txt["version"],
		HTTPTLS:      txt["tls"] == "1",
	}, nil
}

// advertisedIP returns a usable IP address from the mDNS entry, or "" when it
// carried none.
//
// "Usable" excludes link-local addresses. A responder publishes every address
// on the interfaces it advertised on, and on loopback that includes fe80::1 —
// which cannot be dialed without a zone index, so a worker that picked it would
// fail with "no route to host" having had a working address in the same entry.
//
// IPv4 is preferred because it is likelier to be reachable and to appear
// in a certificate's SANs.
func advertisedIP(entry *zeroconf.ServiceEntry) string {
	for _, ip := range entry.AddrIPv4 {
		if !usableIP(ip) {
			continue
		}
		// To4() for the dotted-decimal form: String() on a v4-mapped IPv6
		// address returns "::ffff:a.b.c.d", which is not a valid URL host.
		if ip4 := ip.To4(); ip4 != nil {
			return ip4.String()
		}
		return ip.String()
	}
	for _, ip := range entry.AddrIPv6 {
		if usableIP(ip) {
			return ip.String()
		}
	}
	return ""
}

// usableIP reports whether ip can be dialed from this host as written.
func usableIP(ip net.IP) bool {
	return ip != nil &&
		!ip.IsUnspecified() &&
		!ip.IsLinkLocalUnicast() &&
		!ip.IsLinkLocalMulticast()
}

// lookupHost is net.DefaultResolver.LookupHost, replaced in tests.
var lookupHost = net.DefaultResolver.LookupHost

// resolveHost returns r with NATSURL rewritten to the advertised IP when the
// advertised hostname cannot be resolved on this machine.
//
// The server's default broker URL names the host its SRV record names:
// "<hostname>.local". Resolving that needs an mDNS NSS module. macOS has one
// built in; a headless Linux worker generally does not (no avahi/nss-mdns),
// and there the worker would discover its server correctly and then fail to
// dial it ("no servers available", which names neither the cause nor the
// fix), although the advertisement carries the address.
//
// Only a URL that names the SRV host is touched. Any other host was put there
// by the operator (advertise_url, advertise_urls) and is used as written.
//
// The hostname is preferred when it does resolve, because a TLS broker's
// certificate names hosts far more often than IPs: `sqi-server tls init` puts
// the machine's hostname in the SANs, not its LAN address. Falling back to an
// IP against a TLS broker therefore trades an unresolvable name for a
// certificate mismatch, whose error says what is wrong; the fallback logs a
// warning.
func resolveHost(ctx context.Context, r Result, logger *slog.Logger) Result {
	if r.ipHost == "" || r.srvHost == "" {
		return r // nothing to fall back to
	}
	u, err := url.Parse(r.NATSURL)
	if err != nil {
		return r
	}
	host := u.Hostname()
	if net.ParseIP(host) != nil || !strings.EqualFold(host, r.srvHost) {
		return r // already an IP, or a host the operator chose
	}

	lookupCtx, cancel := context.WithTimeout(ctx, hostLookupTimeout)
	defer cancel()
	if addrs, err := lookupHost(lookupCtx, host); err == nil && len(addrs) > 0 {
		return r
	}

	if port := u.Port(); port != "" {
		u.Host = net.JoinHostPort(r.ipHost, port)
	} else if strings.Contains(r.ipHost, ":") {
		u.Host = "[" + r.ipHost + "]"
	} else {
		u.Host = r.ipHost
	}
	r.NATSURL = u.String()
	logger.WarnContext(ctx,
		"discovery: the advertised hostname does not resolve here; using the advertised IP instead",
		slog.String("hostname", host),
		slog.String("url", r.NATSURL),
		slog.String("note", "if the broker uses TLS, its certificate must cover this IP "+
			"(sqi-server tls init names the hostname, not the address) — install an mDNS "+
			"resolver such as libnss-mdns, or add a hosts entry, to use the name instead"))
	return r
}

// parseTXTRecords converts a slice of "key=value" DNS TXT strings into a map.
// Records without an "=" are stored with an empty string value.
// First occurrence wins on duplicate keys so that a well-formed record is not
// overwritten by a subsequent malformed one.
func parseTXTRecords(records []string) map[string]string {
	out := make(map[string]string, len(records))
	for _, r := range records {
		k, v, _ := strings.Cut(r, "=")
		k = strings.TrimSpace(k)
		if _, exists := out[k]; !exists {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

// Resolve returns the discovered server, applying the following precedence:
//
//  1. If explicitURL is non-empty, return it directly (mDNS bypassed entirely).
//  2. If mdnsEnabled is false, return an error with a clear message.
//  3. Run [Browse] and return what it found.
//
// It returns the whole [Result], not just the URL: the TLS records travel with
// it, and a caller that only took the URL would silently drop the one signal
// that can tell a worker its broker needs TLS.
//
// An explicit URL yields a Result with only NATSURL set — nothing was
// discovered, so nothing is known about the server's transport, and the TLS
// fields stay false rather than claiming otherwise.
//
// This is the single entry point that start.go calls before dialing NATS.
func Resolve(ctx context.Context, explicitURL string, mdnsEnabled bool, timeout time.Duration, logger *slog.Logger) (Result, error) {
	// Explicit URL bypasses mDNS entirely.
	if explicitURL != "" {
		logger.InfoContext(
			ctx, "discovery: using explicit NATS URL (mDNS bypassed)",
			slog.String("url", explicitURL),
		)
		return Result{NATSURL: explicitURL}, nil
	}

	// mDNS disabled: log the settings to change and return the sentinel.
	if !mdnsEnabled {
		logger.ErrorContext(ctx, "discovery: mDNS is disabled and no explicit NATS URL is configured; "+
			"set nats.url in configuration or enable discovery.enable_mdns")
		return Result{}, ErrDiscoveryDisabled
	}

	return Browse(ctx, timeout, logger)
}
