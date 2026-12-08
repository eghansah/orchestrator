package types

import "testing"

func TestIngressTLSPolicyValidation(t *testing.T) {
	policy := DefaultIngressTLSPolicy()
	if err := policy.Validate(); err != nil {
		t.Fatalf("default policy rejected: %v", err)
	}
	policy.MinVersion = "TLSv1.3"
	policy.TLS12Ciphers = "ECDHE-ECDSA-AES128-GCM-SHA256"
	policy.TLS13Ciphers = "TLS_AES_128_GCM_SHA256"
	if err := policy.Validate(); err != nil {
		t.Fatalf("stricter policy rejected: %v", err)
	}
	policy.TLS12Ciphers = "AES128-SHA"
	if err := policy.Validate(); err == nil {
		t.Fatal("static key cipher accepted")
	}
	policy = DefaultIngressTLSPolicy()
	policy.TLS13Ciphers = "TLS_AES_128_GCM_SHA256\nmaxconn 0"
	if err := policy.Validate(); err == nil {
		t.Fatal("configuration injection accepted")
	}
}
