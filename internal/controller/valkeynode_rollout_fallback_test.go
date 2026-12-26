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
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vclient "github.com/valkey-io/valkey-go"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// rolloutTLSFixture holds a CA, a server certificate signed by it, and the
// secret the operator reads them from.
type rolloutTLSFixture struct {
	caPEM   []byte
	certPEM []byte
	keyPEM  []byte
	secret  *corev1.Secret
}

func newRolloutTLSFixture(t *testing.T) *rolloutTLSFixture {
	t.Helper()
	f := &rolloutTLSFixture{}

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "rollout-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	f.caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serverTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "valkey-c.ns.svc.cluster.local"},
		DNSNames:     []string{"valkey-c.ns.svc.cluster.local", "valkey-c-headless.ns.svc.cluster.local"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTmpl, caCert, &serverKey.PublicKey, caKey)
	require.NoError(t, err)
	f.certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER})
	serverKeyDER, err := x509.MarshalECPrivateKey(serverKey)
	require.NoError(t, err)
	f.keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: serverKeyDER})

	f.secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "c-server", Namespace: "ns"},
		Data: map[string][]byte{
			tlsSecretKeyCA:   f.caPEM,
			tlsSecretKeyCert: f.certPEM,
			tlsSecretKeyKey:  f.keyPEM,
		},
	}
	return f
}

// rolloutDialNode returns node "c-0-0" in namespace "ns" with TLS from
// secret "c-server" and a pod IP, shaped for ClientProvider.ForNode. A nil
// clientAuth models a roll to Optional; the Required form models a node
// that has not been rolled yet.
func rolloutDialNode(clientAuth *valkeyiov1alpha1.NodeTLSClientAuthSpec) *valkeyiov1alpha1.ValkeyNode {
	node := newTestValkeyNode("c-0-0", "ns")
	node.Labels = map[string]string{LabelCluster: "c"}
	node.Status.PodIP = "10.0.0.1"
	node.Spec.TLS = &valkeyiov1alpha1.NodeTLSSpec{
		ServerName: "valkey-c.ns.svc.cluster.local",
		Certificates: valkeyiov1alpha1.NodeTLSCertificates{
			Server: valkeyiov1alpha1.NodeCertificateRef{SecretName: "c-server"},
		},
		ClientAuth: clientAuth,
	}
	return node
}

// TestGetTLSConfigWithFallback_OptionalBuildsFallback: the primary config
// under clientAuth Optional presents no certificate while the fallback
// presents the server certificate, and building the fallback leaves the
// primary untouched.
func TestGetTLSConfigWithFallback_OptionalBuildsFallback(t *testing.T) {
	f := newRolloutTLSFixture(t)
	c := providerTestClient(t, f.secret)

	primary, fallback, _, err := getTLSConfigWithFallback(context.Background(), c, "c-server", "valkey-c.ns.svc.cluster.local", "ns", false, true)
	require.NoError(t, err)
	require.NotNil(t, primary)
	assert.Empty(t, primary.Certificates, "primary config must not present a client certificate under Optional")
	require.NotNil(t, fallback, "fallback must be built under Optional")
	assert.Len(t, fallback.Certificates, 1, "fallback presents the server certificate")
	assert.Equal(t, "valkey-c.ns.svc.cluster.local", primary.ServerName)
	assert.NotSame(t, primary, fallback, "fallback must be a clone, not a mutation of the primary")
}

// TestGetTLSConfigWithFallback_RequiredNoFallback: under Required mode the
// primary already presents the certificate, so no fallback is built.
func TestGetTLSConfigWithFallback_RequiredNoFallback(t *testing.T) {
	f := newRolloutTLSFixture(t)
	c := providerTestClient(t, f.secret)

	primary, fallback, _, err := getTLSConfigWithFallback(context.Background(), c, "c-server", "valkey-c.ns.svc.cluster.local", "ns", true, false)
	require.NoError(t, err)
	require.NotNil(t, primary)
	assert.Len(t, primary.Certificates, 1, "primary presents the certificate under Required")
	assert.Nil(t, fallback)
}

// TestGetTLSConfigWithFallback_MissingCertKeepsPrimary: a secret without
// cert/key entries degrades to the primary config alone instead of failing
// the whole dial path.
func TestGetTLSConfigWithFallback_MissingCertKeepsPrimary(t *testing.T) {
	f := newRolloutTLSFixture(t)
	broken := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "c-server", Namespace: "ns"},
		Data:       map[string][]byte{tlsSecretKeyCA: f.caPEM},
	}
	c := providerTestClient(t, broken)

	primary, fallback, _, err := getTLSConfigWithFallback(context.Background(), c, "c-server", "valkey-c.ns.svc.cluster.local", "ns", false, true)
	require.NoError(t, err)
	require.NotNil(t, primary)
	assert.Nil(t, fallback, "fallback is best-effort: an unusable secret leaves the primary alone")
}

// TestForNodeClientAuthRollFallback pins the node side of the
// ClientProvider dial path: ForNode must arm the client-cert fallback
// exactly like ForCluster, so a clientAuth roll cannot stall node dials on
// pods that have not restarted yet.
func TestForNodeClientAuthRollFallback(t *testing.T) {
	ctx := context.Background()
	certRefused := errors.New("remote error: tls: certificate required")

	t.Run("Optional retries a refused node dial with the fallback", func(t *testing.T) {
		f := newRolloutTLSFixture(t)
		c := providerTestClient(t, operatorPasswordSecretFor("c", "ns"), f.secret)
		var got []vclient.ClientOption
		p := NewClientProvider(c, c, valkey.NewPool(valkey.DefaultIdleTTL, rolloutNewClientScript(&got, &stubClient{}, certRefused)))

		c1, err := p.ForNode(ctx, rolloutDialNode(nil))
		require.NoError(t, err)
		require.Len(t, got, 2, "the refused primary dial must be retried with the fallback")
		require.NotNil(t, got[0].TLSConfig)
		assert.Empty(t, got[0].TLSConfig.Certificates, "Optional-mode primary must present no client certificate")
		require.NotNil(t, got[1].TLSConfig)
		assert.Len(t, got[1].TLSConfig.Certificates, 1, "the retry must present the node server certificate")
		require.NotNil(t, c1)
	})

	t.Run("Required presents the certificate on the first dial", func(t *testing.T) {
		f := newRolloutTLSFixture(t)
		c := providerTestClient(t, operatorPasswordSecretFor("c", "ns"), f.secret)
		var got []vclient.ClientOption
		p := NewClientProvider(c, c, valkey.NewPool(valkey.DefaultIdleTTL, rolloutNewClientScript(&got, &stubClient{}, certRefused)))

		_, err := p.ForNode(ctx, rolloutDialNode(&valkeyiov1alpha1.NodeTLSClientAuthSpec{Mode: valkeyiov1alpha1.TLSAuthClientsRequired}))
		require.NoError(t, err)
		require.Len(t, got, 1, "Required mode presents the certificate on the primary dial and needs no retry")
		require.NotNil(t, got[0].TLSConfig)
		assert.Len(t, got[0].TLSConfig.Certificates, 1)
	})

	t.Run("the cluster's retry shares the pooled client of a node still on Required", func(t *testing.T) {
		// Mid-roll, the cluster spec is Optional while the ValkeyNode of a
		// pod that has not restarted is still Required. That ValkeyNode is not
		// in the API here, so ForCluster dials with the cluster's spec.
		f := newRolloutTLSFixture(t)
		c := providerTestClient(t, operatorPasswordSecretFor("c", "ns"), f.secret)
		var got []vclient.ClientOption
		p := NewClientProvider(c, c, valkey.NewPool(valkey.DefaultIdleTTL, rolloutNewClientScript(&got, &stubClient{}, certRefused)))
		cluster := &valkeyiov1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"},
			Spec: valkeyiov1alpha1.ValkeyClusterSpec{
				Networking: &valkeyiov1alpha1.NetworkingSpec{
					TLS: &valkeyiov1alpha1.TLSSpec{
						ServerName:   new("valkey-c.ns.svc.cluster.local"),
						Certificates: valkeyiov1alpha1.TLSCertificates{Server: valkeyiov1alpha1.CertificateSource{SecretName: "c-server"}},
					},
				},
			},
		}
		required := rolloutDialNode(&valkeyiov1alpha1.NodeTLSClientAuthSpec{Mode: valkeyiov1alpha1.TLSAuthClientsRequired})

		_, err := p.ForNode(ctx, required)
		require.NoError(t, err)
		require.Len(t, got, 1)
		dial, err := p.ForCluster(ctx, cluster)
		require.NoError(t, err)
		_, err = dial(ctx, "10.0.0.1:6379")
		require.NoError(t, err)
		require.Len(t, got, 2, "only the refused primary dial is new; the retry reuses the node's client")
		_, err = p.ForNode(ctx, required)
		require.NoError(t, err)
		assert.Len(t, got, 2, "the node's client must survive the cluster's retry")
	})

	t.Run("Optional builds primary and fallback from a single secret read", func(t *testing.T) {
		f := newRolloutTLSFixture(t)
		c := providerTestClient(t, operatorPasswordSecretFor("c", "ns"), f.secret)
		cr := &countingReader{Reader: c}
		var got []vclient.ClientOption
		p := NewClientProvider(c, cr, valkey.NewPool(valkey.DefaultIdleTTL, rolloutNewClientScript(&got, &stubClient{}, certRefused)))

		_, err := p.ForNode(ctx, rolloutDialNode(nil))
		require.NoError(t, err)
		assert.EqualValues(t, 1, cr.gets.Load(), "node dials must build primary and fallback from a single secret read")
		require.NotEmpty(t, got)
		require.NotNil(t, got[0].TLSConfig)
		assert.Empty(t, got[0].TLSConfig.Certificates)
	})
}

// TestClientCertificateRefused pins the errors that arm the clientAuth-roll
// fallback: the TLS 1.3 "certificate required" alert, the TLS 1.2
// "handshake failure" form, and the reset a TLS 1.3 refusal can surface as.
func TestClientCertificateRefused(t *testing.T) {
	cases := []struct {
		name string
		err  string
		want bool
	}{
		{"tls13 certificate required", "remote error: tls: certificate required", true},
		{"tls12 handshake failure", "remote error: tls: handshake failure", true},
		{"tls13 refusal seen as a reset", "write tcp 10.0.0.2:41234->10.0.0.1:6379: write: connection reset by peer", true},
		{"wrongpass is not a cert refusal", "WRONGPASS invalid username-password pair", false},
		{"dial refused is not a cert refusal", "dial tcp 127.0.0.1:6379: connect: connection refused", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		if got := clientCertificateRefused(errors.New(tc.err)); got != tc.want {
			t.Errorf("%s: clientCertificateRefused(%q) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
	if clientCertificateRefused(nil) {
		t.Error("nil error must not be a cert refusal")
	}
	reset := fmt.Errorf("dial: %w", &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)})
	if !clientCertificateRefused(reset) {
		t.Errorf("a wrapped ECONNRESET must arm the retry: %v", reset)
	}
}

// TestGetTLSConfigWithFallback_FallbackReadFailureNotSilent: when the
// secret read fails, the caller gets the error instead of a primary config
// with no fallback.
func TestGetTLSConfigWithFallback_FallbackReadFailureNotSilent(t *testing.T) {
	f := newRolloutTLSFixture(t)
	missing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "nope", Namespace: "ns"},
		Data:       map[string][]byte{tlsSecretKeyCA: f.caPEM},
	}
	c := providerTestClient(t, missing)

	_, _, _, err := getTLSConfigWithFallback(context.Background(), c, "c-server", "valkey-c.ns.svc.cluster.local", "ns", false, true)
	require.Error(t, err, "a failed secret read must surface, not silently drop the fallback")
}
