package provider

import (
	"os"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// HostFile is the type of a spec's attribute that is the path of a file on the
// host whose content the type reads, such as a compose file. The resource
// must come after a file resource of the config that writes it.
type HostFile string

// Content returns what the file holds, or will hold once the config's file
// resource for it is applied: a plan sees a change to it before it is written.
func (f HostFile) Content(c *resource.Ctx) ([]byte, error) {
	if content, ok := c.Files[string(f)]; ok {
		return content, nil
	}
	return os.ReadFile(string(f))
}
