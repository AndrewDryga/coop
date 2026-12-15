//go:build acpe2e

package box

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// SeedAppleACP accepts just the installed stock image from the operator's
// verified store. The disposable ACP state still has to pass its own network
// checks. Never copy the store, project approvals or previous run evidence.
func SeedAppleACP(ctx context.Context, rt runtime.Runtime, source, local string, exposed []string) error {
	host, err := networkstate.OpenExisting(filepath.Join(source, "network"), exposed)
	if err != nil {
		return err
	}
	defer host.Close()
	id := appleStockID(ctx, rt, host)
	if id == "" {
		return errors.New("run coop net setup before testing Apple Container")
	}
	test, err := networkstate.Open(filepath.Join(local, "network"), exposed)
	if err != nil {
		return err
	}
	defer test.Close()
	return test.ApproveProjectBuild("apple-stock-"+appleBase(), baseDefHash(), id)
}
