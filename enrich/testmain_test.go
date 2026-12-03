package enrich

import (
	"os"
	"testing"

	"github.com/fxinfo24/ARTEX/db"
)

func TestMain(m *testing.M) {
	db.SuffixTestDatabase("enrich")
	os.Exit(m.Run())
}
