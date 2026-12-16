package tfinstall

import (
	"bytes"
	_ "embed"
	"fmt"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
)

// hashicorpKey is HashiCorp's public release key (primary fingerprint
// C874011F0AB405110D02105534365D9472D7468F). Releases are signed by its
// signing subkey C820C6D5CD27AB87, so the whole key is the key ring.
//
//go:embed hashicorp.asc
var hashicorpKey []byte

const (
	armorBegin = "-----BEGIN PGP PUBLIC KEY BLOCK-----"
	armorEnd   = "-----END PGP PUBLIC KEY BLOCK-----"
)

// EmbeddedKey returns a copy of the HashiCorp public key built into the
// package.
func EmbeddedKey() []byte {
	return bytes.Clone(hashicorpKey)
}

// KeyFingerprints returns the upper-case hex primary fingerprint of every key
// in armored, in order.
func KeyFingerprints(armored []byte) ([]string, error) {
	ring, err := parseKeyring(armored)
	if err != nil {
		return nil, err
	}
	fps := make([]string, 0, len(ring))
	for _, e := range ring {
		fps = append(fps, entityFingerprint(e))
	}
	return fps, nil
}

func entityFingerprint(e *openpgp.Entity) string {
	return strings.ToUpper(fmt.Sprintf("%x", e.PrimaryKey.Fingerprint))
}

// parseKeyring reads every armored public key block in armored and joins the
// keys. openpgp.ReadArmoredKeyRing alone stops after the first block, which
// would silently drop a refreshed key appended after an old one.
func parseKeyring(armored []byte) (openpgp.EntityList, error) {
	rest := string(armored)
	var ring openpgp.EntityList
	for {
		start := strings.Index(rest, armorBegin)
		if start < 0 {
			break
		}
		end := strings.Index(rest[start:], armorEnd)
		if end < 0 {
			return nil, fmt.Errorf("%w: an armored block has no end line", ErrKeyInvalid)
		}
		block := rest[start : start+end+len(armorEnd)]
		list, err := openpgp.ReadArmoredKeyRing(strings.NewReader(block))
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrKeyInvalid, err)
		}
		for _, e := range list {
			if e.PrivateKey != nil {
				return nil, fmt.Errorf("%w: the block holds a private key", ErrKeyInvalid)
			}
		}
		ring = append(ring, list...)
		rest = rest[start+end+len(armorEnd):]
	}
	if len(ring) == 0 {
		return nil, fmt.Errorf("%w: no public key block found", ErrKeyInvalid)
	}
	return ring, nil
}
