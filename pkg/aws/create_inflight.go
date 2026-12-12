package aws

import "time"

// CreateInFlightWindow bounds how long a "starting" row counts as a create
// that may still be applying. The create-handler Lambda times out at 15
// minutes, so a row still "starting" after this window belongs to a create
// that died without recording a failure, and destroying it is safe again.
const CreateInFlightWindow = 20 * time.Minute

// CreateInFlight reports whether meta describes a create that may still be
// applying, and how long until the window closes. Only the --remote starting
// row carries status "starting"; the row a finished create writes carries no
// status, and a failed create is marked "failed".
//
// A destroy must not run while a create is applying: the ttl-handler destroys
// with -lock=false, so it reads the state before the apply has written its
// resources, finds nothing, reports success, and deletes the row while the
// instance keeps running (found live 2026-12-11 through a capacity link).
func CreateInFlight(meta *SandboxMetadata, now time.Time) (bool, time.Duration) {
	if meta == nil || meta.Status != "starting" || meta.CreatedAt.IsZero() {
		return false, 0
	}
	wait := meta.CreatedAt.Add(CreateInFlightWindow).Sub(now)
	if wait <= 0 {
		return false, 0
	}
	return true, wait
}
