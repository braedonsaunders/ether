package localmedia

import (
	"cmp"
	"os"

	"github.com/braedonsaunders/ether/internal/localmedia/scan"
)

// The tests keep their files in the temp folder, which is a tmpfs on some
// systems. Ether reads such files only on Play.
func init() { scan.AssumeDisk(cmp.Or(os.Getenv("GOTMPDIR"), os.TempDir())) }
