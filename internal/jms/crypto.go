package jms

import (
	"crypto/aes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"strings"

	"github.com/OpenTritium/jump-over/internal/model"
)

func encryptPassword(password, encodedKey string) (string, error) {
	keyBytes, err := base64.StdEncoding.DecodeString(strings.Trim(encodedKey, "\"' "))
	if err != nil {
		return "", model.Errorf("LOGIN_PROTOCOL_ERROR", "invalid login public key encoding")
	}
	block, _ := pem.Decode(keyBytes)
	if block == nil {
		return "", model.Errorf("LOGIN_PROTOCOL_ERROR", "missing login RSA public key")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return "", model.Errorf("LOGIN_PROTOCOL_ERROR", "invalid login public key")
	}
	publicKey, ok := parsed.(*rsa.PublicKey)
	if !ok {
		return "", model.Errorf("LOGIN_PROTOCOL_ERROR", "login public key must be RSA")
	}
	seed := make([]byte, 12)
	if _, err := rand.Read(seed); err != nil {
		return "", err
	}
	aesKey := []byte(base64.RawURLEncoding.EncodeToString(seed))
	// JumpServer's login wire protocol requires PKCS#1 v1.5; OAEP is incompatible.
	// The SA1019 exception is scoped to this call in .golangci.yml.
	wrapped, err := rsa.EncryptPKCS1v15(rand.Reader, publicKey, aesKey)
	if err != nil {
		return "", model.Errorf("LOGIN_PROTOCOL_ERROR", "cannot encrypt login key")
	}
	cipher, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", err
	}
	plaintext := []byte(password)
	padded := make([]byte, (len(plaintext)+aes.BlockSize-1)/aes.BlockSize*aes.BlockSize)
	copy(padded, plaintext)
	for offset := 0; offset < len(padded); offset += aes.BlockSize {
		cipher.Encrypt(padded[offset:offset+aes.BlockSize], padded[offset:offset+aes.BlockSize])
	}
	return base64.StdEncoding.EncodeToString(wrapped) + ":" + base64.StdEncoding.EncodeToString(padded), nil
}

type nativeClient struct {
	ID    string `json:"id"`
	Value string `json:"value"`
	Token struct {
		ID    string `json:"id"`
		Value string `json:"value"`
	} `json:"token"`
	Endpoint struct {
		Host string `json:"host"`
		Port int    `json:"port"`
	} `json:"endpoint"`
}

func decodeClientURL(raw string) (nativeClient, error) {
	var client nativeClient
	encoded, ok := strings.CutPrefix(raw, "jms://")
	if !ok {
		return client, model.Errorf("PROTOCOL_ERROR", "connection response did not contain a jms client URL")
	}
	encoded = strings.TrimRight(encoded, "=")
	data, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return client, model.Errorf("PROTOCOL_ERROR", "invalid native connection response encoding")
	}
	if err := json.Unmarshal(data, &client); err != nil {
		return client, model.Errorf("PROTOCOL_ERROR", "invalid native connection response")
	}
	return client, nil
}
