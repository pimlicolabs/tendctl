package resources

import (
	"fmt"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// loginError refuses a URL that holds a password or token. It leaves the URL
// out: errors are in the logs that the check keeps it out of. instead says where
// the login goes, "" when there is no other place.
func loginError(attr, instead string) error {
	text := attr + " holds a password or token, which plans and logs would show"
	if instead != "" {
		text += ": " + instead
	}
	return resource.PlainError(text)
}

// badURL says what the value of attr must be instead. A password with a "/" or a
// "%" in it makes a URL one that cannot be read, so nobody can say whether an "@"
// is behind a login, and a query can hold a token: a value with an "@" or a "?" is
// left out.
func badURL(attr, value, must string) error {
	if strings.ContainsAny(value, "@?") {
		return resource.PlainError(attr + " " + must)
	}
	return fmt.Errorf("%s %q %s", attr, value, must)
}
