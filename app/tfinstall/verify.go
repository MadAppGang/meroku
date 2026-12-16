package tfinstall

import (
	"bytes"
	"errors"
	"regexp"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	pgperrors "github.com/ProtonMail/go-crypto/openpgp/errors"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

var sumsLine = regexp.MustCompile(`^([0-9a-f]{64})  (\S.*)$`)

// verifySums checks the detached signature over the exact bytes of sums and
// returns the primary fingerprint of the key that made it.
func (in *Installer) verifySums(version, sumsURL string, sums, sig []byte) (string, error) {
	cfg := &packet.Config{Time: in.now}
	signer, err := openpgp.CheckDetachedSignature(in.keyring, bytes.NewReader(sums), bytes.NewReader(sig), cfg)
	if err != nil {
		kind := KindSignature
		if errors.Is(err, pgperrors.ErrKeyExpired) {
			kind = KindKeyExpired
		}
		return "", &VerifyError{Version: version, URL: sumsURL, Kind: kind, Err: err}
	}
	if signer == nil {
		return "", &VerifyError{Version: version, URL: sumsURL, Kind: KindSignature, Detail: "no signer"}
	}
	return entityFingerprint(signer), nil
}

// sumFor returns the hex SHA-256 the verified sums give for name.
func sumFor(sums []byte, name string) (string, bool) {
	for _, line := range strings.Split(string(sums), "\n") {
		m := sumsLine.FindStringSubmatch(strings.TrimSuffix(line, "\r"))
		if m != nil && m[2] == name {
			return m[1], true
		}
	}
	return "", false
}
