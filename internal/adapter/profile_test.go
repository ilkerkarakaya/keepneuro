package adapter

import (
	"os"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestMain(m *testing.M) { os.Exit(testutil.RunIsolated(m)) }
