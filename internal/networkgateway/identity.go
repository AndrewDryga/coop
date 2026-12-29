package networkgateway

import "github.com/AndrewDryga/coop/internal/randid"

// Identity binds private IPC in both directions to one frozen execution. UID
// authenticates the service role; it cannot identify a stale/swapped run volume.
type Identity struct {
	Clock             ClockDomain `json:"clock"`
	RunID             string      `json:"run_id"`
	Epoch             string      `json:"gateway_epoch"`
	PolicyFingerprint string      `json:"policy_fingerprint"`
}

func (i Identity) Valid() bool {
	return i.Clock.Valid() && randid.IsHex(i.RunID, 32) && randid.IsHex(i.Epoch, 32) && randid.IsHex(i.PolicyFingerprint, 64)
}

func (i Identity) matchesPeer(other Identity) bool {
	return i.Valid() && other.Valid() && i.RunID == other.RunID && i.Epoch == other.Epoch &&
		i.PolicyFingerprint == other.PolicyFingerprint && i.Clock.matchesPeer(other.Clock)
}
