package contract

import (
	_ "crypto/sha256"
	"fmt"

	"github.com/distribution/reference"
)

// Image resolves a reference to its repository, tag or digest, and registry.
// Use the resolved registry to select credentials, including for short names.
func Image(raw string) (repo, tag, registry string, err error) {
	ref, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		return "", "", "", fmt.Errorf("invalid image reference")
	}
	ref = reference.TagNameOnly(ref)
	switch v := ref.(type) {
	case reference.Digested:
		tag = v.Digest().String()
	case reference.Tagged:
		tag = v.Tag()
	default:
		return "", "", "", fmt.Errorf("tag or digest required")
	}
	return ref.Name(), tag, reference.Domain(ref), nil
}
