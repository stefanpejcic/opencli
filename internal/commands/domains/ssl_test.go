// ##############################################################################
// Script Name: internal/commands/domains/ssl_test.go
// Description: Tests for the expiry date of a certificate and the GeoIP database check.
// Usage: go test ./internal/commands/domains/
// Author: Stefan Pejcic
// Created: 24.12.2026
// Last Modified: 24.12.2026
// Company: openpanel.com
// Copyright (c) openpanel.com
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.
// ##############################################################################

package domains

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"testing"
	"time"
)

func TestSSLCertEnd(t *testing.T) {
	end := time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC)
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	c := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: end}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	f := t.TempDir() + "/cert.pem"
	os.WriteFile(f, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	if got, ok := sslCertEnd(f); !ok || got != end.Unix() {
		t.Errorf("got %d %v, want %d", got, ok, end.Unix())
	}
	y, m, d := time.Now().Date()
	if got, ok := sslCertEnd(f + ".missing"); !ok || got != time.Date(y, m, d, 0, 0, 0, 0, time.Local).Unix() {
		t.Errorf("a missing certificate ends today, got %d %v", got, ok)
	}
}

func TestStatsGeoReady(t *testing.T) {
	dir := t.TempDir()
	a, u, c := dir+"/a.tar.gz", dir+"/u.mmdb", dir+"/c.mmdb"
	os.WriteFile(a, []byte("archive"), 0o644)
	os.WriteFile(u, []byte("data"), 0o644)
	os.WriteFile(c, []byte("dat"), 0o644)
	os.Chtimes(a, time.Now(), time.Now().Add(-time.Hour))
	if statsGeoReady(a, u, c) {
		t.Error("a copy that was cut off is not ready")
	}
	os.WriteFile(c, []byte("data"), 0o644)
	if !statsGeoReady(a, u, c) {
		t.Error("unpacked and copied is ready")
	}
	os.Chtimes(a, time.Now(), time.Now().Add(time.Hour))
	if statsGeoReady(a, u, c) {
		t.Error("a newer archive has to be unpacked again")
	}
	if statsGeoReady(a, u, dir+"/missing") {
		t.Error("nothing copied yet")
	}
}
