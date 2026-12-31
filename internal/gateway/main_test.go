package gateway

import (
	"context"
	"os"
	"testing"

	"github.com/podopodo/db_accelerator/internal/pollconn"
)

// The tests run with polling connections, as the serve command does.
// tags: testkit, network_polling
func TestMain(m *testing.M) {
	go pollconn.Govern(context.Background(), true)
	os.Exit(m.Run())
}
