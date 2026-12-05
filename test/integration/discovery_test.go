// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

package integration

// End-to-end coverage of the mDNS discovery path over real multicast.
//
// Everything else in this suite sets DiscoveryEnabled: false, and the unit
// tests cover the two halves separately: the server's advertised TXT records
// and the worker's parsing of them. These tests join the halves, in
// particular for the TLS signals: a server advertising a tls:// nats_url has no
// effect unless the worker reads it.
//
// These tests use real multicast, advertised on loopback only. See
// multicast_test.go for the preflight and for why a foreign sqi-server on the
// network makes these tests refuse to run.

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/config"
	serverdiscovery "github.com/uberware/sqi/internal/discovery"
	"github.com/uberware/sqi/internal/server"
	workerconfig "github.com/uberware/sqi/internal/worker/config"
	workerdiscovery "github.com/uberware/sqi/internal/worker/discovery"
)

// advertise starts a real mDNS responder describing a server with the given
// TLS posture, and returns its instance name.
func advertise(t *testing.T, httpTLS, natsTLS bool) string {
	t.Helper()
	instance := instanceName(t, "sqi-disco")
	natsURL := "nats://127.0.0.1:14222"
	if natsTLS {
		natsURL = "tls://127.0.0.1:14222"
	}
	resp, err := serverdiscovery.New(serverdiscovery.Config{
		Enabled:      true,
		InstanceName: instance,
		HTTPAddr:     "127.0.0.1:18080",
		NATSURL:      natsURL,
		HTTPTLS:      httpTLS,
		// Loopback only: a test must not announce a service on the network it
		// runs on.
		Interfaces: loopbackIfaces(),
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("responder New: %v", err)
	}
	if err := resp.Start(context.Background()); err != nil {
		t.Fatalf("responder Start: %v", err)
	}
	t.Cleanup(resp.Shutdown)
	return instance
}

// browseOnce browses for this test's advertisement and returns the result.
func browseOnce(t *testing.T) workerdiscovery.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	found, err := workerdiscovery.Browse(ctx, 10*time.Second, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("Browse: %v", err)
	}
	return found
}

// TestDiscovery_FoundAfterTheAnnouncements: a worker that starts browsing
// once the server's startup announcements are over is answered by the
// responder's reply to its query, and zeroconf's browser drops a reply that
// carries no address. The responder is given its addresses explicitly for
// this: given none, zeroconf takes a reply's addresses from the interface the
// query arrived on, which the network stack does not report on Windows, so
// every reply there would carry none. Only a Windows run can show that
// failure.
func TestDiscovery_FoundAfterTheAnnouncements(t *testing.T) {
	requireMulticast(t)
	noForeignServer(t)

	instance := advertise(t, false, false)
	// zeroconf announces twice, 1 s apart, after a probe of up to 1 s: by
	// 5 s every announcement has gone out.
	time.Sleep(5 * time.Second)

	if found := browseOnce(t); found.InstanceName != instance {
		t.Errorf("found %q, want %q", found.InstanceName, instance)
	}
}

// TestDiscovery_ShutdownRightAfterStart stops responders the moment they start,
// under the race detector. grandcat/zeroconf's receive goroutines called the
// shutdown WaitGroup's Add themselves, so a Shutdown that had to wait for one
// raced its Add; the race detector reported it only when Wait blocked, so the
// cycle is repeated. It needs registration on loopback, not a round trip.
func TestDiscovery_ShutdownRightAfterStart(t *testing.T) {
	lo := loopbackIfaces()
	if len(lo) == 0 || !anyAdvertisable(lo) {
		skipOrFail(t, "loopback cannot carry an advertisement on this host; "+
			"see docs/development.md for the two loopback settings")
		return
	}
	for i := range 50 {
		resp, err := serverdiscovery.New(serverdiscovery.Config{
			Enabled:      true,
			InstanceName: instanceName(t, "sqi-stop"),
			HTTPAddr:     "127.0.0.1:18080",
			NATSURL:      "nats://127.0.0.1:14222",
			Interfaces:   lo,
		}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("cycle %d: responder New: %v", i, err)
		}
		if err := resp.Start(context.Background()); err != nil {
			t.Fatalf("cycle %d: responder Start: %v", i, err)
		}
		resp.Shutdown()
	}
}

// TestDiscovery_TLSRecordsCrossTheWire joins the halves the unit tests cover
// separately: the server's own config decides the TXT records, they travel
// over real multicast, and the worker's parser reads them back.
func TestDiscovery_TLSRecordsCrossTheWire(t *testing.T) {
	requireMulticast(t)
	noForeignServer(t)

	tests := []struct {
		name             string
		httpTLS, natsTLS bool
	}{
		{"plaintext farm", false, false},
		{"tls on both listeners", true, true},
		{"broker tls only", false, true},
		{"api tls only", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance := advertise(t, tt.httpTLS, tt.natsTLS)
			found := browseOnce(t)

			// A result from another server would otherwise look like a
			// parsing error.
			if found.InstanceName != instance {
				t.Fatalf("discovered %q, want this test's %q", found.InstanceName, instance)
			}
			if found.NATSTLS != tt.natsTLS {
				t.Errorf("NATSTLS = %v, want %v (the nats_url scheme did not survive the wire)", found.NATSTLS, tt.natsTLS)
			}
			if found.HTTPTLS != tt.httpTLS {
				t.Errorf("HTTPTLS = %v, want %v (tls TXT record did not survive the wire)", found.HTTPTLS, tt.httpTLS)
			}
			wantScheme := "nats://"
			if tt.natsTLS {
				wantScheme = "tls://"
			}
			if !strings.HasPrefix(found.NATSURL, wantScheme) {
				t.Errorf("NATSURL = %q, want a %s URL", found.NATSURL, wantScheme)
			}
		})
	}
}

// TestDiscovery_AdvertisedBrokerTLSReachesWorkerConfig runs the whole consumer
// chain over real multicast: server config → TXT records → wire → parse →
// the worker's TLS decision.
//
// If nothing reads the advertised records, a worker discovering a TLS farm
// attempts plaintext and fails with an error naming neither the cause nor the
// setting that fixes it.
func TestDiscovery_AdvertisedBrokerTLSReachesWorkerConfig(t *testing.T) {
	requireMulticast(t)
	noForeignServer(t)

	t.Run("auto enables TLS from the advertisement alone", func(t *testing.T) {
		advertise(t, true, true)
		found := browseOnce(t)

		// A worker with nothing configured: no URL, no CA, no tls_enabled.
		// Only the advertisement can turn TLS on here.
		cfg := workerconfig.NATSConfig{TLSEnabled: workerconfig.TLSAuto}
		if cfg.UseTLS(false) {
			t.Fatal("fixture is wrong: this config already wanted TLS before discovery")
		}
		workerdiscovery.ApplyTLS(context.Background(), &cfg, found, slog.New(slog.DiscardHandler))
		if !cfg.UseTLS(false) {
			t.Error("a discovered TLS-required broker did not enable TLS under auto")
		}
	})

	t.Run("plaintext farm leaves the worker plaintext", func(t *testing.T) {
		advertise(t, false, false)
		found := browseOnce(t)

		cfg := workerconfig.NATSConfig{TLSEnabled: workerconfig.TLSAuto}
		workerdiscovery.ApplyTLS(context.Background(), &cfg, found, slog.New(slog.DiscardHandler))
		if cfg.UseTLS(false) {
			t.Error("a plaintext farm turned TLS on; the default deployment would break")
		}
	})
}

// TestDiscovery_RealBinaryFindsItsServerOverMDNS is the full stack: a real
// sqi-server advertising over mDNS with TLS on both listeners, and a real
// sqi-worker subprocess given no nats.url, which has to discover the
// server, learn from the tls:// scheme of the advertised nats_url that the
// broker requires TLS, and register.
func TestDiscovery_RealBinaryFindsItsServerOverMDNS(t *testing.T) {
	// This is the only test here that opens a listener beyond loopback, so it
	// runs only when discovery testing is asked for explicitly (`make
	// test-discovery` or the CI job), never as part of `make
	// test-integration`.
	//
	// It needs that listener. The advertisement carries this machine's
	// hostname (entryToResult keeps entry.HostName), so the worker can dial that
	// name whatever interface the announcement went out on, and a
	// loopback-bound broker is unreachable there: bound to 127.0.0.1, the
	// worker discovers the server and then fails with "no servers
	// available". Advertising a loopback literal instead would change
	// production behavior to suit a test.
	if !multicastRequired() {
		t.Skip("binds the test broker to all interfaces; run `make test-discovery` to include it")
	}
	requireMulticast(t)
	noForeignServer(t)

	// Two consequences of the advertisement carrying a hostname, both of them
	// what a real deployment does:
	//
	//  1. The broker must bind all interfaces, per the note above.
	//  2. The certificate must cover the name or the address the worker ends up
	//     dialing. Advertisements here are loopback-only, so "<hostname>.local"
	//     is answered by nothing the system resolver queries and the worker
	//     falls back to the advertised IP (see discovery.resolveHost). The
	//     certificate therefore covers the loopback addresses as well as the
	//     hostname.
	host, err := os.Hostname()
	if err != nil {
		t.Fatalf("os.Hostname: %v", err)
	}
	host = strings.TrimSuffix(host, ".local")
	dir := tlsMaterialFor(t, []string{host, host + ".local", "localhost", "127.0.0.1", "::1"})

	so := storeFor(t, filepath.Join(t.TempDir(), "sqi.db"))
	joinToken := seedJoinToken(t, so, "discovery-e2e")

	certFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")
	instance := instanceName(t, "sqi-e2e")

	ts := startBrokerAuthServer(t, so, func(cfg *server.Config) {
		cfg.HTTPTLS = config.TLSConfig{Enabled: true, CertFile: certFile, KeyFile: keyFile}
		cfg.NATS.Embedded.TLS = config.NATSTLSConfig{Enabled: true, CertFile: certFile, KeyFile: keyFile}
		cfg.NATS.Auth.EnrollmentEndpointEnabled = true
		// Reachable at the advertised hostname, per (1) above.
		cfg.NATS.Embedded.Addr = strings.Replace(cfg.NATS.Embedded.Addr, "127.0.0.1", "0.0.0.0", 1)
		cfg.DiscoveryEnabled = true
		cfg.DiscoveryInstanceName = instance
		cfg.DiscoveryInterfaces = loopbackIfaces()
	})

	farmID, queueID := seedFarmAndQueue(t, ts)
	caFile := filepath.Join(dir, "ca.crt")

	// No SQI_WORKER_NATS_URL: the worker must find the broker over mDNS, and
	// the scheme of the discovered nats_url tells it the transport.
	startRealWorkerNoWait(t, ts, farmID, queueID, nil, []string{
		// Blank out the harness default so the worker has no URL to fall back
		// on: applyNATSEnv ignores an empty value, so nats.url stays unset and
		// mDNS is the only way this worker can find its broker.
		"SQI_WORKER_NATS_URL=",
		"SQI_WORKER_DISCOVERY_ENABLE_MDNS=true",
		"SQI_WORKER_DISCOVERY_MDNS_TIMEOUT=15s",
		"SQI_WORKER_NATS_TLS_CA_FILE=" + caFile,
		"SQI_WORKER_NATS_SERVER_URL=https://" + ts.HTTPAddr,
		"SQI_WORKER_NATS_SERVER_TLS_CA_FILE=" + caFile,
		"SQI_WORKER_NATS_JOIN_TOKEN=" + joinToken,
	}, true)

	if id := findOnlineWorker(t, ts, farmID, 60*time.Second); id == "" {
		t.Fatal("worker never came online: mDNS discovery, TLS from the advertisement, or enrollment failed")
	}
}
