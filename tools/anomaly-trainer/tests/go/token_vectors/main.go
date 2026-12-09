// Command token_vectors writes a service access token signed by the Go
// platform-auth Signer, for the Python trainer's auth tests:
//
//	go run . > ../../testdata/go_service_token.json
//
// The private key is generated in memory and discarded; only the public key
// and the signed token are written.
package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"

	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/google/uuid"
)

func main() {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	signer := &auth.Signer{Key: key, KeyID: "anomaly-trainer-vector", ServiceID: "anomaly-trainer"}
	tenant := uuid.MustParse("3f1b9a52-6c4d-4e8f-9a0b-1c2d3e4f5a6b")
	token, err := signer.Sign(tenant, "urn:fraud:decision-engine-service", []string{"anomaly-models:submit"}, auth.Principal{})
	if err != nil {
		panic(err)
	}
	pub, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	out := map[string]any{
		"description": "Service access token signed by backend/platform-auth Signer.Sign (Go). The private key was generated in memory and discarded.",
		"public_key_pem": string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub})),
		"key_id": signer.KeyID, "service_id": signer.ServiceID, "tenant_id": tenant.String(),
		"audience": "urn:fraud:decision-engine-service", "capabilities": []string{"anomaly-models:submit"},
		"service_ttl_seconds": int(auth.ServiceTTL.Seconds()),
		"token": token,
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}
