package postgres

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/pem"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

//go:embed image.txt
var pinnedImage string

var Image = strings.TrimSpace(pinnedImage)

const (
	DataMount           = "/var/lib/postgresql"
	DataDirectory       = DataMount + "/18/docker"
	UserID        int64 = 999
	Port                = 5432
	Username            = "graft"
	Database            = "postgres"
)

//go:embed start.sh
var StartScript string

//go:embed ready.sh
var ReadinessScript string

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func NewCredentials(host string) (map[string][]byte, error) {
	if len(host) > 253 || !strings.Contains(host, ".") {
		return nil, errors.New("expected a PostgreSQL service DNS name")
	}
	for label := range strings.SplitSeq(host, ".") {
		if !dnsLabel.MatchString(label) {
			return nil, errors.New("invalid PostgreSQL service DNS label")
		}
	}

	root, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	ca := &x509.Certificate{
		Subject:               pkix.Name{CommonName: "Graft branch CA"},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(48 * time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &root.PublicKey, root)
	if err != nil {
		return nil, err
	}
	server := &x509.Certificate{
		Subject:     pkix.Name{CommonName: "Graft PostgreSQL"},
		DNSNames:    []string{host},
		NotBefore:   ca.NotBefore,
		NotAfter:    ca.NotAfter,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, server, ca, &key.PublicKey, root)
	if err != nil {
		return nil, err
	}
	privateKey, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}

	return map[string][]byte{
		"username": []byte(Username),
		"password": []byte(rand.Text()),
		"database": []byte(Database),
		"port":     []byte(strconv.Itoa(Port)),
		"host":     []byte(host),
		"ca.crt":   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER}),
		"tls.crt":  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}),
		"tls.key":  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey}),
	}, nil
}
