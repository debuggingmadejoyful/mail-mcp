package vault

import (
	"bytes"
	"testing"
)

func TestSealedValueOpensOnlyWithItsBindingAndKey(t *testing.T) {
	v, err := New(GenerateKey())
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("refresh-token-value")
	sealed, err := v.Seal(secret, "account-1")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, secret) {
		t.Fatal("the sealed value holds the plaintext")
	}
	opened, err := v.Open(sealed, "account-1")
	if err != nil || !bytes.Equal(opened, secret) {
		t.Fatalf("round trip: %q, %v", opened, err)
	}
	if _, err := v.Open(sealed, "account-2"); err == nil {
		t.Fatal("a value sealed for one account opened for another")
	}
	other, _ := New(GenerateKey())
	if _, err := other.Open(sealed, "account-1"); err == nil {
		t.Fatal("a value opened under a different key")
	}
	again, _ := v.Seal(secret, "account-1")
	if bytes.Equal(again, sealed) {
		t.Fatal("sealing twice gave the same bytes, so the nonce is reused")
	}
}

func TestKeyMustBeThirtyTwoBytesOfBase64(t *testing.T) {
	for _, bad := range []string{"", "not base64!", "c2hvcnQ="} {
		if _, err := New(bad); err == nil {
			t.Errorf("key %q accepted", bad)
		}
	}
}
