package jobs

import (
	"log/slog"
	"os"
	"testing"

	"github.com/caredai/gstor/libs/store/pgtest"
)

var (
	discard = slog.New(slog.DiscardHandler)
	srv     *pgtest.Server
)

func TestMain(m *testing.M) {
	os.Exit(pgtest.Main(m, func(s *pgtest.Server) { srv = s }))
}
