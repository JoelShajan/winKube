package contract

import "testing"

func TestImageReferences(t *testing.T) {
	for ref, expected := range map[string][3]string{
		"sample":                            {"docker.io/library/sample", "latest", "docker.io"},
		"registry.example:5000/org/app:tag": {"registry.example:5000/org/app", "tag", "registry.example:5000"},
		"team/image@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": {"docker.io/team/image", "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "docker.io"},
	} {
		repo, tag, host, err := Image(ref)
		if err != nil || [3]string{repo, tag, host} != expected {
			t.Fatal(ref, repo, tag, host, err)
		}
	}
	if _, _, _, err := Image("../invalid"); err == nil {
		t.Fatal("expected error")
	}
}
