package box

import (
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/nativedocker"
)

func TestNativeOnlineFixtureProcess(t *testing.T) { nativedocker.Process(t) }
