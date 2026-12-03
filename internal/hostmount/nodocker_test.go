//go:build !integration

package hostmount

import (
	"os"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/nodocker"
)

// The unit tests never reach this machine's Docker (#2397).
func TestMain(m *testing.M) { os.Exit(nodocker.Main(m)) }
