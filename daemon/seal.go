package daemon

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
)

// sealPrefix marks values encrypted by sealSecret so unsealSecret can
// distinguish sealed values from plaintext written before
// SMALLCLOUD_STATE_KEY was set.
const sealPrefix = "enc:v1:"

// deriveStateKey turns a passphrase into a 32-byte AES-256 key.
func deriveStateKey(passphrase string) []byte {
	sum := sha256.Sum256([]byte(passphrase))
	return sum[:]
}

func sealSecret(key, plaintext []byte) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := gcm.Seal(nonce, nonce, plaintext, nil)
	return sealPrefix + base64.RawStdEncoding.EncodeToString(out), nil
}

func unsealSecret(key []byte, value string) (string, error) {
	raw, err := base64.RawStdEncoding.DecodeString(value[len(sealPrefix):])
	if err != nil {
		return "", fmt.Errorf("decode sealed secret: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("sealed secret too short")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", fmt.Errorf("unseal secret (wrong SMALLCLOUD_STATE_KEY?): %w", err)
	}
	return string(plain), nil
}

// sealEnvMap returns a copy of env with every value sealed. Values already
// sealed are re-sealed (fresh nonce); the live map is never mutated.
func sealEnvMap(key []byte, env map[string]string) (map[string]string, error) {
	if env == nil {
		return nil, nil
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		if len(v) >= len(sealPrefix) && v[:len(sealPrefix)] == sealPrefix {
			pv, err := unsealSecret(key, v)
			if err != nil {
				return nil, err
			}
			v = pv
		}
		sealed, err := sealSecret(key, []byte(v))
		if err != nil {
			return nil, err
		}
		out[k] = sealed
	}
	return out, nil
}

func unsealEnvMap(key []byte, env map[string]string) (map[string]string, error) {
	if env == nil {
		return nil, nil
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		if len(v) >= len(sealPrefix) && v[:len(sealPrefix)] == sealPrefix {
			plain, err := unsealSecret(key, v)
			if err != nil {
				return nil, err
			}
			out[k] = plain
		} else {
			out[k] = v // plaintext written before the key was set — migrate on next save
		}
	}
	return out, nil
}
