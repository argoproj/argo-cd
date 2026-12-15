package git

import (
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
)

const (
	symbolicRefPrefix = "ref: "
	// sha256HexLength is the length of a hexadecimal SHA-256 object ID
	sha256HexLength = 64
)

// Reference is a Git reference whose object ID may be SHA-1 or SHA-256.
// go-git v5 fixes the size of plumbing.Hash at compile time, so plumbing.Reference silently corrupts
// the object IDs of SHA-256 repositories.
type Reference struct {
	name   plumbing.ReferenceName
	hash   string
	target plumbing.ReferenceName
}

// NewReferenceFromStrings creates a reference from a name and either an object ID or "ref: <target>".
func NewReferenceFromStrings(name, target string) *Reference {
	if t, ok := strings.CutPrefix(target, symbolicRefPrefix); ok {
		return &Reference{name: plumbing.ReferenceName(name), target: plumbing.ReferenceName(t)}
	}
	return &Reference{name: plumbing.ReferenceName(name), hash: target}
}

// Name returns the full name of the reference.
func (r *Reference) Name() plumbing.ReferenceName { return r.name }

// Hash returns the hexadecimal object ID, or an empty string for a symbolic reference.
func (r *Reference) Hash() string { return r.hash }

// Target returns the target of a symbolic reference.
func (r *Reference) Target() plumbing.ReferenceName { return r.target }

// IsSymbolic returns whether the reference points to another reference.
func (r *Reference) IsSymbolic() bool { return r.target != "" }

// Strings returns the representation accepted by NewReferenceFromStrings.
func (r *Reference) Strings() [2]string {
	if r.IsSymbolic() {
		return [2]string{r.name.String(), symbolicRefPrefix + r.target.String()}
	}
	return [2]string{r.name.String(), r.hash}
}

func fromPlumbingReferences(refs []*plumbing.Reference) []*Reference {
	res := make([]*Reference, 0, len(refs))
	for _, ref := range refs {
		s := ref.Strings()
		res = append(res, NewReferenceFromStrings(s[0], s[1]))
	}
	return res
}

// isSHA256AdvertisementError returns whether go-git failed to decode a reference advertisement because
// the remote repository uses the SHA-256 object format.
func isSHA256AdvertisementError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "object-format=sha256")
}

// isObjectFormatMismatchError returns whether the git CLI refused to talk to a remote because the local
// and remote repositories use different object formats.
func isObjectFormatMismatchError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "mismatched algorithms")
}

// parseLsRemote parses the output of `git ls-remote --symref`. Annotated tags resolve to the commit they
// point to, matching listRemote.
func parseLsRemote(out string) []*Reference {
	var res []*Reference
	seen := map[string]int{}
	for line := range strings.Lines(out) {
		value, name, ok := strings.Cut(strings.TrimRight(line, "\r\n"), "\t")
		if !ok {
			continue
		}
		if tag, peeled := strings.CutSuffix(name, "^{}"); peeled {
			if i, ok := seen[tag]; ok {
				res[i] = NewReferenceFromStrings(tag, value)
			}
			continue
		}
		// A symbolic reference is printed twice: first its target, then the object ID it resolves to.
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = len(res)
		res = append(res, NewReferenceFromStrings(name, value))
	}
	return res
}
