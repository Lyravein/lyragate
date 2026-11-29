package store

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
)

// The envelope is magic[8], envelope version[4], JSON format version[4],
// key fingerprint[32], random GCM nonce[12], then ciphertext with its tag.
// Every header byte preceding the nonce is authenticated as GCM AAD.
const (
	envelopeMagic     = "AEGISENC"
	envelopeVersion   = uint32(1)
	fingerprintOffset = 16
	headerSize        = fingerprintOffset + sha256.Size
	nonceSize         = 12
)

func keyFingerprint(key []byte) []byte {
	h := sha256.New()
	_, _ = h.Write([]byte("aegis/store/key-fingerprint/v1\x00"))
	_, _ = h.Write(key)
	return h.Sum(nil)
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, ErrKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrKey
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrKey
	}
	return gcm, nil
}

// encode deliberately accepts an explicit format version so migration fixtures
// can exercise historical envelopes without shipping a fabricated old schema.
func encode(key []byte, version uint32, plain json.RawMessage) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, headerSize+nonceSize, headerSize+nonceSize+len(plain)+gcm.Overhead())
	copy(out, envelopeMagic)
	binary.BigEndian.PutUint32(out[8:12], envelopeVersion)
	binary.BigEndian.PutUint32(out[12:16], version)
	copy(out[fingerprintOffset:headerSize], keyFingerprint(key))
	nonce := out[headerSize : headerSize+nonceSize]
	if _, err := rand.Read(nonce); err != nil {
		return nil, errEncryption
	}
	return gcm.Seal(out, nonce, plain, out[:headerSize]), nil
}

func decode(key, data []byte) (json.RawMessage, uint32, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, 0, err
	}
	if len(data) < headerSize+nonceSize+gcm.Overhead() || !bytes.Equal(data[:8], []byte(envelopeMagic)) {
		return nil, 0, ErrCorrupt
	}
	ev := binary.BigEndian.Uint32(data[8:12])
	if ev > envelopeVersion {
		return nil, 0, ErrNewerVersion
	}
	if ev != envelopeVersion {
		return nil, 0, ErrCorrupt
	}
	if subtle.ConstantTimeCompare(data[fingerprintOffset:headerSize], keyFingerprint(key)) != 1 {
		return nil, 0, ErrKey
	}
	version := binary.BigEndian.Uint32(data[12:16])
	plain, err := gcm.Open(nil, data[headerSize:headerSize+nonceSize], data[headerSize+nonceSize:], data[:headerSize])
	if err != nil {
		return nil, 0, ErrKey
	}
	if version > FormatVersion {
		clear(plain)
		return nil, version, ErrNewerVersion
	}
	if !json.Valid(plain) {
		clear(plain)
		return nil, 0, ErrCorrupt
	}
	return plain, version, nil
}
