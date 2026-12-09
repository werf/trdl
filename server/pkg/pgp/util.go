package pgp

import (
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/hashicorp/go-hclog"
	"github.com/samber/lo"
)

// VerifyPGPSignatures counts pgpSignatures verified by pgpKeys towards requiredNumberOfVerifiedSignatures, each signer
// at most once. verifiedSigners holds the primary key fingerprints of the signers counted so far and is returned with
// the newly counted ones appended.
func VerifyPGPSignatures(pgpSignatures []string, signedReaderFunc func() (io.Reader, error), pgpKeys, verifiedSigners []string, requiredNumberOfVerifiedSignatures int, logger hclog.Logger) ([]string, int, error) {
	if requiredNumberOfVerifiedSignatures == 0 {
		return verifiedSigners, 0, nil
	}

	for _, pgpSignature := range pgpSignatures {
		for _, pgpKey := range pgpKeys {
			keyring, err := openpgp.ReadArmoredKeyRing(strings.NewReader(pgpKey))
			if err != nil {
				return nil, 0, err
			}

			signedReader, err := signedReaderFunc()
			if err != nil {
				return nil, 0, err
			}

			signer, err := openpgp.CheckArmoredDetachedSignature(keyring, signedReader, strings.NewReader(pgpSignature), nil)
			if err != nil {
				if logger != nil {
					logger.Debug(fmt.Sprintf("[DEBUG-SIGNATURES] VerifyPGPSignatures -- will skip pgpKey due to error: %s\n>%v<", err, pgpKey))
				}
				continue
			}

			signerFingerprint := hex.EncodeToString(signer.PrimaryKey.Fingerprint)
			if lo.Contains(verifiedSigners, signerFingerprint) {
				if logger != nil {
					logger.Debug(fmt.Sprintf("[DEBUG-SIGNATURES] VerifyPGPSignatures -- will skip signature of already counted signer %s", signerFingerprint))
				}
				break
			}

			verifiedSigners = append(verifiedSigners, signerFingerprint)
			requiredNumberOfVerifiedSignatures--
			if requiredNumberOfVerifiedSignatures == 0 {
				return verifiedSigners, 0, nil
			}
			break
		}
	}

	return verifiedSigners, requiredNumberOfVerifiedSignatures, nil
}
