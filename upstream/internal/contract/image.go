package contract

import (
	_ "crypto/sha256"
	"fmt"

	"github.com/distribution/reference"
)

// Normalize before selecting credentials. A registry port is not an image tag.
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
