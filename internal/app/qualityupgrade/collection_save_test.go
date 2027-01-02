package qualityupgrade_test

import (
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
)

// Tests read a collection's list right after saving it, however busy the machine is.
func init() { collections.SaveWait = 10 * time.Minute }
