/*
Copyright 2026 Valkey Contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vclient "github.com/valkey-io/valkey-go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// rolloutTLSDialFixture holds a CA, an intermediate CA and a server certificate
// from the intermediate, plus a live TLS listener whose handshake demands a
// client certificate, as a Valkey node still on clientAuth.mode: Required does
// during a clientAuth roll.
type rolloutTLSDialFixture struct {
	listener net.Listener
	addr     string
	refused  chan struct{}
	accepted chan struct{}
	caPool   *x509.CertPool
	caPEM    []byte
	certPEM  []byte
	keyPEM   []byte
	cert     tls.Certificate
	// intermediatePEM is the chain of the intermediate CA that issue uses.
	intermediatePEM []byte
	// issue returns a certificate chain from the intermediate, and its key, for
	// dnsName and 127.0.0.1. edit, if not nil, changes its template.
	issue func(dnsName string, edit func(*x509.Certificate)) (certPEM, keyPEM []byte)
	// addIntermediate makes issue use a new intermediate below the current one,
	// limited to eku if any is given.
	addIntermediate func(eku ...x509.ExtKeyUsage)

	// dialTrace records each handshake outcome for failure diagnostics.
	// It is owned by the fixture: handler goroutines only send to it
	// (non-blocking, so a full buffer drops a trace line instead of
	// blocking the handshake), and only the test goroutine reads from
	// it. It is never closed, so a late handler send cannot panic the
	// test binary.
	dialTrace  chan string
	traceStart time.Time
}

// newRolloutTLSDialFixture starts the listener. Each edit, if any, changes the
// listener's config and the root CA's template before they are used.
func newRolloutTLSDialFixture(t *testing.T, edits ...func(listener *tls.Config, root *x509.Certificate)) *rolloutTLSDialFixture {
	t.Helper()
	f := &rolloutTLSDialFixture{
		refused:    make(chan struct{}, 8),
		accepted:   make(chan struct{}, 8),
		caPool:     x509.NewCertPool(),
		dialTrace:  make(chan string, 64),
		traceStart: time.Now(),
	}

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "rollout-dial-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	listenerCfg := &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	for _, edit := range edits {
		edit(listenerCfg, caTmpl)
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	f.caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	require.True(t, f.caPool.AppendCertsFromPEM(f.caPEM), "failed to add CA to pool")
	issuer, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	var issuerKey any = caKey

	f.issue = func(dnsName string, edit func(*x509.Certificate)) (certPEM, keyPEM []byte) {
		serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		serverTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(2),
			Subject:      pkix.Name{CommonName: "rollout-dial-server"},
			DNSNames:     []string{dnsName},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		if edit != nil {
			edit(serverTmpl)
		}
		serverDER, err := x509.CreateCertificate(rand.Reader, serverTmpl, issuer, &serverKey.PublicKey, issuerKey)
		require.NoError(t, err)
		serverKeyDER, err := x509.MarshalECPrivateKey(serverKey)
		require.NoError(t, err)
		return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}), f.intermediatePEM...),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: serverKeyDER})
	}
	f.addIntermediate = func(eku ...x509.ExtKeyUsage) {
		certPEM, keyPEM := f.issue("intermediate", func(c *x509.Certificate) {
			c.Subject.CommonName = issuer.Subject.CommonName + "-intermediate"
			c.IsCA, c.BasicConstraintsValid, c.KeyUsage, c.ExtKeyUsage = true, true, x509.KeyUsageCertSign, eku
		})
		intermediate, err := tls.X509KeyPair(certPEM, keyPEM)
		require.NoError(t, err)
		f.intermediatePEM, issuer, issuerKey = certPEM, intermediate.Leaf, intermediate.PrivateKey
	}
	f.addIntermediate()
	f.certPEM, f.keyPEM = f.issue("localhost", nil)
	f.cert, err = tls.X509KeyPair(f.certPEM, f.keyPEM)
	require.NoError(t, err)

	listenerCfg.Certificates = []tls.Certificate{f.cert}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", listenerCfg)
	require.NoError(t, err)
	f.listener = ln
	f.addr = ln.Addr().String()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				tc := c.(*tls.Conn)
				_ = tc.SetReadDeadline(time.Now().Add(5 * time.Second))
				if err := tc.Handshake(); err != nil {
					select {
					case f.dialTrace <- fmt.Sprintf("t=%d REFUSED: %v", time.Since(f.traceStart).Milliseconds(), err):
					default:
					}
					select {
					case f.refused <- struct{}{}:
					default:
					}
				} else {
					select {
					case f.dialTrace <- fmt.Sprintf("t=%d ACCEPTED", time.Since(f.traceStart).Milliseconds()):
					default:
					}
					select {
					case f.accepted <- struct{}{}:
					default:
					}
				}
				// Give the fatal alert time to reach the client before
				// Close can turn into a TCP reset, which on some platforms
				// surfaces as a generic connection-aborted read error on the
				// client instead of the certificate_required alert itself.
				time.Sleep(100 * time.Millisecond)
				_ = c.Close()
			}(conn)
		}
	}()

	t.Cleanup(func() { _ = ln.Close() })
	return f
}

// drainDialTrace empties the fixture-owned trace without closing it: a
// handler goroutine may still be mid-handshake and sending to it, and a
// send on a closed channel would panic the test binary.
func (f *rolloutTLSDialFixture) drainDialTrace(t *testing.T) {
	t.Helper()
	for {
		select {
		case msg := <-f.dialTrace:
			t.Logf("TRACE %s", msg)
		default:
			return
		}
	}
}

// rolloutDialClusterSecret returns the TLS secret holding the fixture's CA
// and server certificate, named for a cluster that reads "vc-tls" in
// namespace "ns".
func rolloutDialClusterSecret(f *rolloutTLSDialFixture) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "vc-tls", Namespace: "ns"},
		Data: map[string][]byte{
			tlsSecretKeyCA:   f.caPEM,
			tlsSecretKeyCert: f.certPEM,
			tlsSecretKeyKey:  f.keyPEM,
		},
	}
}

// rolloutDialCluster returns cluster "vc" in namespace "ns" with TLS from
// secret "vc-tls". A nil clientAuth models a roll to Optional; the Required
// form models a cluster that has not been rolled.
func rolloutDialCluster(clientAuth *valkeyiov1alpha1.TLSClientAuthSpec) *valkeyiov1alpha1.ValkeyCluster {
	return &valkeyiov1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "vc", Namespace: "ns"},
		Spec: valkeyiov1alpha1.ValkeyClusterSpec{
			Networking: &valkeyiov1alpha1.NetworkingSpec{
				TLS: &valkeyiov1alpha1.TLSSpec{
					ServerName:   new("localhost"),
					Certificates: valkeyiov1alpha1.TLSCertificates{Server: valkeyiov1alpha1.CertificateSource{SecretName: "vc-tls"}},
					ClientAuth:   clientAuth,
				},
			},
		},
	}
}

// rolloutNewClientScript answers each dial by whether it presents a client
// certificate: a dial presenting none is refused with certRefused, as by a
// pod still on clientAuth.mode: Required, and a dial presenting the server
// certificate is answered with stub. It records every option it sees.
func rolloutNewClientScript(got *[]vclient.ClientOption, stub *stubClient, certRefused error) func(vclient.ClientOption) (vclient.Client, error) {
	return func(opt vclient.ClientOption) (vclient.Client, error) {
		*got = append(*got, opt)
		if opt.TLSConfig == nil || len(opt.TLSConfig.Certificates) == 0 {
			return nil, certRefused
		}
		return stub, nil
	}
}

// TestForClusterClientAuthRollFallback drives a real provider backed by a
// real client pool against the live RequireAnyClientCert fixture: in
// Optional mode the primary dial is refused and the fallback retry
// completes the handshake; in Required mode the primary presents the
// certificate and is accepted on the first dial. Both configurations come
// from a single secret read.
func TestForClusterClientAuthRollFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("Optional retries a refused scrape dial with the fallback", func(t *testing.T) {
		f := newRolloutTLSDialFixture(t)
		defer f.drainDialTrace(t)
		c := providerTestClient(t, operatorPasswordSecret(), rolloutDialClusterSecret(f))
		p := NewClientProvider(c, c, valkey.NewPool(valkey.DefaultIdleTTL, vclient.NewClient))
		dial, err := p.ForCluster(ctx, rolloutDialCluster(nil))
		require.NoError(t, err)
		require.NotNil(t, dial)

		_, _ = dial(ctx, f.addr)
		select {
		case <-f.accepted:
		case <-time.After(3 * time.Second):
			t.Fatal("fallback dial never completed its handshake")
		}
		select {
		case <-f.refused:
		default:
			t.Fatal("expected the primary dial to be refused before the fallback retry")
		}
	})

	t.Run("Required presents the certificate on the first dial", func(t *testing.T) {
		f := newRolloutTLSDialFixture(t)
		defer f.drainDialTrace(t)
		c := providerTestClient(t, operatorPasswordSecret(), rolloutDialClusterSecret(f))
		p := NewClientProvider(c, c, valkey.NewPool(valkey.DefaultIdleTTL, vclient.NewClient))
		dial, err := p.ForCluster(ctx, rolloutDialCluster(&valkeyiov1alpha1.TLSClientAuthSpec{Mode: new(valkeyiov1alpha1.TLSAuthClientsRequired)}))
		require.NoError(t, err)
		require.NotNil(t, dial)

		_, _ = dial(ctx, f.addr)
		select {
		case <-f.accepted:
		case <-time.After(3 * time.Second):
			t.Fatal("Required-mode dial never completed its handshake")
		}
		select {
		case <-f.refused:
			t.Fatal("Required-mode primary dial must present a certificate and be accepted, not refused")
		default:
		}
	})

	t.Run("Optional builds primary and fallback from a single secret read", func(t *testing.T) {
		f := newRolloutTLSDialFixture(t)
		c := providerTestClient(t, operatorPasswordSecret(), rolloutDialClusterSecret(f))
		cr := &countingReader{Reader: c}
		var got []vclient.ClientOption
		p := NewClientProvider(c, cr, valkey.NewPool(valkey.DefaultIdleTTL, rolloutNewClientScript(&got, &stubClient{}, errors.New("remote error: tls: certificate required"))))
		dial, err := p.ForCluster(ctx, rolloutDialCluster(nil))
		require.NoError(t, err)
		assert.EqualValues(t, 1, cr.gets.Load(), "primary and fallback must be built from a single secret read")
		require.NotNil(t, dial)

		_, err = dial(ctx, "10.0.0.1:6379")
		require.NoError(t, err)
		require.NotEmpty(t, got)
		require.NotNil(t, got[0].TLSConfig)
		assert.Empty(t, got[0].TLSConfig.Certificates, "Optional-mode primary must present no certificate")
	})

	t.Run("a refused dial the fallback completes keeps the cached TLS config", func(t *testing.T) {
		f := newRolloutTLSDialFixture(t)
		c := providerTestClient(t, operatorPasswordSecret(), rolloutDialClusterSecret(f))
		cr := &countingReader{Reader: c}
		var got []vclient.ClientOption
		p := NewClientProvider(c, cr, valkey.NewPool(valkey.DefaultIdleTTL, rolloutNewClientScript(&got, &stubClient{}, errors.New("remote error: tls: certificate required"))))

		for range 3 {
			dial, err := p.ForCluster(ctx, rolloutDialCluster(nil))
			require.NoError(t, err)
			_, err = dial(ctx, "10.0.0.1:6379")
			require.NoError(t, err)
		}
		assert.EqualValues(t, 1, cr.gets.Load(), "a dial the fallback completed must not drop the cached config")
	})

	t.Run("a dial the fallback cannot complete drops the cached TLS config", func(t *testing.T) {
		f := newRolloutTLSDialFixture(t)
		c := providerTestClient(t, operatorPasswordSecret(), rolloutDialClusterSecret(f))
		cr := &countingReader{Reader: c}
		refused := errors.New("remote error: tls: certificate required")
		p := NewClientProvider(c, cr, valkey.NewPool(valkey.DefaultIdleTTL, func(vclient.ClientOption) (vclient.Client, error) {
			return nil, refused
		}))

		for range 2 {
			dial, err := p.ForCluster(ctx, rolloutDialCluster(nil))
			require.NoError(t, err)
			_, err = dial(ctx, "10.0.0.1:6379")
			require.ErrorIs(t, err, refused)
		}
		assert.EqualValues(t, 2, cr.gets.Load(), "a failed fallback dial must make the next lookup read the secret")
	})
}

// TestForClusterNodeNotRolledYet changes the cluster's TLS settings and dials a
// live pod the roll has not reached. The pod's certificate carries "localhost"
// and "127.0.0.1". The pod still requires a client certificate, as it does until
// it restarts into clientAuth Optional.
func TestForClusterNodeNotRolledYet(t *testing.T) {
	ctx := context.Background()
	usages := func(ku x509.KeyUsage, eku ...x509.ExtKeyUsage) func(*x509.Certificate) {
		return func(c *x509.Certificate) { c.KeyUsage, c.ExtKeyUsage = ku, eku }
	}
	const sign, server, client = x509.KeyUsageDigitalSignature, x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth
	for name, tc := range map[string]struct {
		newServerName string
		// reissue, if not nil, edits a certificate from the same CA for
		// newServerName only, which then replaces the one in the Secret.
		reissue func(*x509.Certificate)
		// anyCA reissues it from an intermediate for any use.
		anyCA bool
		// root, if not nil, edits the root CA's template.
		root func(*x509.Certificate)
		// otherCA names the Secret the change fills with another CA's
		// certificate; empty keeps the pod's Secret.
		otherCA string
		// bothRoots keeps the pod's root in the new Secret's ca.crt.
		bothRoots bool
		// noRoot leaves only the intermediate in the Secret's ca.crt.
		noRoot       bool
		wantAccepted bool
	}{
		"serverName changed, certificate reissued":               {newServerName: "new.example", reissue: usages(sign, server, client), wantAccepted: true},
		"serverName changed, new certificate without usages":     {newServerName: "new.example", reissue: usages(0), wantAccepted: true},
		"serverName changed, new certificate not for clients":    {newServerName: "new.example", reissue: usages(sign, server)},
		"serverName changed, new certificate not for servers":    {newServerName: "new.example", reissue: usages(sign, client)},
		"serverName changed, new certificate for any use":        {newServerName: "new.example", reissue: usages(sign, x509.ExtKeyUsageAny)},
		"serverName changed, new certificate not for signatures": {newServerName: "new.example", reissue: usages(x509.KeyUsageKeyEncipherment, server, client)},
		"serverName changed, new certificate expired":            {newServerName: "new.example", reissue: func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) }},
		"serverName changed, new intermediate for any use":       {newServerName: "new.example", reissue: usages(sign, server, client), anyCA: true},
		"serverName changed, root for any use":                   {newServerName: "new.example", reissue: usages(sign, server, client), root: usages(x509.KeyUsageCertSign, x509.ExtKeyUsageAny)},
		"serverName changed, only the intermediate in ca.crt":    {newServerName: "new.example", reissue: usages(sign, server, client), noRoot: true},
		"serverName the certificate lacks":                       {newServerName: "wrong.example"},
		"new Secret from another CA":                             {newServerName: "valkey-vc.ns.svc.cluster.local", otherCA: "new-tls"},
		"new Secret from another CA, both roots":                 {newServerName: "valkey-vc.ns.svc.cluster.local", otherCA: "new-tls", bothRoots: true},
		"CA replaced inside the Secret":                          {newServerName: "valkey-vc.ns.svc.cluster.local", otherCA: "vc-tls"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRolloutTLSDialFixture(t, func(_ *tls.Config, root *x509.Certificate) {
				if tc.root != nil {
					tc.root(root)
				}
			})
			defer f.drainDialTrace(t)
			cluster := rolloutDialCluster(nil)
			c := providerTestClient(t, operatorPasswordSecret(), rolloutDialClusterSecret(f), unrolledNode(cluster, "127.0.0.1"))
			p := NewClientProvider(c, c, valkey.NewPool(valkey.DefaultIdleTTL, vclient.NewClient))
			// The scrape before the change leaves its TLS configs cached.
			_, err := p.ForCluster(ctx, cluster)
			require.NoError(t, err)

			tlsSpec := cluster.Spec.Networking.TLS
			tlsSpec.ServerName = &tc.newServerName
			secret := rolloutDialClusterSecret(f)
			if tc.anyCA {
				f.addIntermediate(x509.ExtKeyUsageAny)
			}
			if tc.reissue != nil {
				secret.Data[tlsSecretKeyCert], secret.Data[tlsSecretKeyKey] = f.issue(tc.newServerName, tc.reissue)
			}
			if tc.otherCA != "" {
				secret = testTLSSecret(t)
				secret.Name = tc.otherCA
			}
			if tc.bothRoots {
				secret.Data[tlsSecretKeyCA] = append(secret.Data[tlsSecretKeyCA], f.caPEM...)
			}
			if tc.noRoot {
				secret.Data[tlsSecretKeyCA] = f.intermediatePEM
			}
			_ = c.Delete(ctx, secret)
			require.NoError(t, c.Create(ctx, secret))
			tlsSpec.Certificates.Server.SecretName = secret.Name
			dial, err := p.ForCluster(ctx, cluster)
			require.NoError(t, err)
			// The listener is no Valkey server, so the dial fails either way.
			_, _ = dial(ctx, f.addr)
			assert.Equal(t, tc.wantAccepted, len(f.accepted) > 0)
		})
	}
}

// TestForClusterTLS12HandshakeFailureFallback pins the TLS 1.2 form of the
// refusal. The certificate_required alert does not exist in TLS 1.2, so a
// pod still enforcing clientAuth.mode: Required on a tls-protocols:
// TLSv1.2 port refuses the primary dial with a generic "handshake failure"
// instead; the fallback must arm for that spelling too, or the operator
// cannot reach a pod between its ValkeyNode's update and its restart.
func TestForClusterTLS12HandshakeFailureFallback(t *testing.T) {
	ctx := context.Background()
	f := newRolloutTLSDialFixture(t, func(l *tls.Config, _ *x509.Certificate) { l.MaxVersion = tls.VersionTLS12 })
	defer f.drainDialTrace(t)
	c := providerTestClient(t, operatorPasswordSecret(), rolloutDialClusterSecret(f))
	p := NewClientProvider(c, c, valkey.NewPool(valkey.DefaultIdleTTL, vclient.NewClient))
	dial, err := p.ForCluster(ctx, rolloutDialCluster(nil))
	require.NoError(t, err)

	_, _ = dial(ctx, f.addr)
	select {
	case <-f.accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("fallback dial never completed its handshake")
	}
}

// TestForClusterFallbackRetrySemantics pins the retry rules at the pooled
// provider: only a client-cert refusal retries, only once, and only when a
// fallback was armed.
func TestForClusterFallbackRetrySemantics(t *testing.T) {
	ctx := context.Background()
	certRefused := errors.New("remote error: tls: certificate required")
	connRefused := errors.New("dial tcp 10.0.0.1:6379: connect: connection refused")

	t.Run("retries a refused dial with the fallback TLS config", func(t *testing.T) {
		f := newRolloutTLSDialFixture(t)
		c := providerTestClient(t, operatorPasswordSecret(), rolloutDialClusterSecret(f))
		var got []vclient.ClientOption
		p := NewClientProvider(c, c, valkey.NewPool(valkey.DefaultIdleTTL, rolloutNewClientScript(&got, &stubClient{}, certRefused)))
		dial, err := p.ForCluster(ctx, rolloutDialCluster(nil))
		require.NoError(t, err)

		cl, err := dial(ctx, "10.0.0.1:6379")
		require.NoError(t, err)
		require.Len(t, got, 2, "the refused primary dial must be retried with the fallback")
		require.NotNil(t, got[0].TLSConfig)
		assert.Empty(t, got[0].TLSConfig.Certificates, "Optional-mode primary must present no client certificate")
		require.NotNil(t, got[1].TLSConfig)
		assert.Len(t, got[1].TLSConfig.Certificates, 1, "the retry must present the node server certificate")
		require.NotNil(t, cl)
	})

	t.Run("a failed retry returns both errors", func(t *testing.T) {
		f := newRolloutTLSDialFixture(t)
		c := providerTestClient(t, operatorPasswordSecret(), rolloutDialClusterSecret(f))
		badCert := errors.New("remote error: tls: bad certificate")
		script := func(opt vclient.ClientOption) (vclient.Client, error) {
			if opt.TLSConfig == nil || len(opt.TLSConfig.Certificates) == 0 {
				return nil, certRefused
			}
			return nil, badCert
		}
		p := NewClientProvider(c, c, valkey.NewPool(valkey.DefaultIdleTTL, script))
		dial, err := p.ForCluster(ctx, rolloutDialCluster(nil))
		require.NoError(t, err)

		cl, err := dial(ctx, "10.0.0.1:6379")
		require.ErrorIs(t, err, certRefused)
		require.ErrorIs(t, err, badCert)
		assert.NotContains(t, err.Error(), "\n", "the error reaches condition messages, so it stays on one line")
		assert.Nil(t, cl)
	})

	t.Run("does not retry when the error is not a client-cert refusal", func(t *testing.T) {
		f := newRolloutTLSDialFixture(t)
		c := providerTestClient(t, operatorPasswordSecret(), rolloutDialClusterSecret(f))
		var got []vclient.ClientOption
		script := func(opt vclient.ClientOption) (vclient.Client, error) {
			got = append(got, opt)
			return nil, connRefused
		}
		p := NewClientProvider(c, c, valkey.NewPool(valkey.DefaultIdleTTL, script))
		dial, err := p.ForCluster(ctx, rolloutDialCluster(nil))
		require.NoError(t, err)

		cl, err := dial(ctx, "10.0.0.1:6379")
		require.ErrorIs(t, err, connRefused)
		assert.Len(t, got, 1)
		assert.Nil(t, cl)
	})

	t.Run("does not retry without a fallback config", func(t *testing.T) {
		// A secret without cert/key entries cannot arm a fallback, so the
		// refusal surfaces unchanged. Pods cannot restart onto it either, so the
		// ValkeyNode's serverName is not tried, even by a pod that refuses the
		// cluster's.
		f := newRolloutTLSDialFixture(t)
		noCert := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "vc-tls", Namespace: "ns"},
			Data:       map[string][]byte{tlsSecretKeyCA: f.caPEM},
		}
		cluster := rolloutDialCluster(nil)
		node := unrolledNode(cluster, "10.0.0.1")
		node.Spec.TLS.ServerName = "old.example"
		c := providerTestClient(t, operatorPasswordSecret(), noCert, node)
		var got []vclient.ClientOption
		wrongName := &tls.CertificateVerificationError{Err: x509.HostnameError{Certificate: &x509.Certificate{}, Host: "valkey-vc.ns.svc.cluster.local"}}
		p := NewClientProvider(c, c, valkey.NewPool(valkey.DefaultIdleTTL, func(opt vclient.ClientOption) (vclient.Client, error) {
			got = append(got, opt)
			if opt.InitAddress[0] == "10.0.0.1:6379" {
				return nil, wrongName
			}
			return nil, certRefused
		}))
		dial, err := p.ForCluster(ctx, cluster)
		require.NoError(t, err)

		cl, err := dial(ctx, "10.0.0.1:6379")
		require.ErrorIs(t, err, wrongName)
		assert.Len(t, got, 1, "the ValkeyNode's serverName must not be tried")
		assert.Nil(t, cl)

		cl, err = dial(ctx, "10.0.0.2:6379")
		require.ErrorIs(t, err, certRefused)
		assert.Len(t, got, 2, "without a fallback the refused dial must not be retried")
		assert.Nil(t, cl)
	})

	t.Run("reuses the pooled fallback client on later dials", func(t *testing.T) {
		f := newRolloutTLSDialFixture(t)
		c := providerTestClient(t, operatorPasswordSecret(), rolloutDialClusterSecret(f))
		var got []vclient.ClientOption
		p := NewClientProvider(c, c, valkey.NewPool(valkey.DefaultIdleTTL, rolloutNewClientScript(&got, &stubClient{}, certRefused)))
		dial, err := p.ForCluster(ctx, rolloutDialCluster(nil))
		require.NoError(t, err)

		first, err := dial(ctx, "10.0.0.1:6379")
		require.NoError(t, err)
		require.Len(t, got, 2)

		// The pod has not restarted, so the second dial repeats the refused
		// primary handshake, then reuses the pooled fallback client.
		second, err := dial(ctx, "10.0.0.1:6379")
		require.NoError(t, err)
		require.Len(t, got, 3, "only the primary handshake repeats; the fallback client is reused")
		assert.Same(t, first, second, "later dials must reuse the pooled fallback client")
		require.NotNil(t, got[2].TLSConfig)
		assert.Empty(t, got[2].TLSConfig.Certificates)
	})
}
