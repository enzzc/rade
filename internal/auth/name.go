package auth

import "regexp"

// nameRE is the repository name grammar of the OCI distribution spec:
// lowercase path components separated by slashes.
var nameRE = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)

// ValidName reports whether name is a valid repository name. The spec
// recommends registries accept names up to 255 characters.
func ValidName(name string) bool {
	return len(name) <= 255 && nameRE.MatchString(name)
}
