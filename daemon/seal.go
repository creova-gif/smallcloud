package daemon

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/creova-gif/smallcloud/pkg/config"
)

// sealPrefix marks values encrypted by sealSecret so unsealSecret can
// distinguish sealed values from plaintext written before
// SMALLCLOUD_STATE_KEY was set. Shared with pkg/config, which rejects
// tenant env values carrying it (ValidateEnvEntries).
const sealPrefix = config.StateSealPrefix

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

// errNotSealedBlob marks values that carry the seal prefix but are not
// structurally a sealed blob — plaintext that happens to start with
// "enc:v1:". GCM authentication failures (wrong key) are NOT this error:
// a real blob must keep failing loudly rather than silently persisting
// ciphertext as plaintext.
var errNotSealedBlob = errors.New("not a sealed blob")

func unsealSecret(key []byte, value string) (string, error) {
	raw, err := base64.RawStdEncoding.DecodeString(value[len(sealPrefix):])
	if err != nil {
		return "", fmt.Errorf("%w: decode sealed secret: %v", errNotSealedBlob, err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return "", fmt.Errorf("%w: sealed secret too short", errNotSealedBlob)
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
				if !errors.Is(err, errNotSealedBlob) {
					return nil, err
				}
				// Not a valid sealed blob — plaintext that happens to
				// carry the prefix (legacy data written before
				// ValidateEnvEntries rejected it). Seal it literally
				// instead of failing every SaveState for all tenants.
				pv = v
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
				if !errors.Is(err, errNotSealedBlob) {
					return nil, err
				}
				// Not a valid sealed blob — plaintext that happens to
				// carry the prefix (legacy data written before
				// ValidateEnvEntries rejected it). Keep it as-is; the
				// next SaveState seals it properly.
				out[k] = v
				continue
			}
			out[k] = plain
		} else {
			out[k] = v // plaintext written before the key was set — migrate on next save
		}
	}
	return out, nil
}
