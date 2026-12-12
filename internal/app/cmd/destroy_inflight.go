package cmd

import (
	"fmt"
	"time"

	awspkg "github.com/whereiskurt/klanker-maker/pkg/aws"
)

// refuseDestroyDuringCreate stops km destroy while a --remote create is still
// applying. --remote exits 0 once the event is published, so a refusal inside
// the ttl-handler would be invisible here; and a local destroy would hit the
// create's state lock and offer to retry with -lock=false. Both end with a
// "destroyed" sandbox whose instance keeps running.
func refuseDestroyDuringCreate(sandboxID string, meta *awspkg.SandboxMetadata, now time.Time) error {
	inFlight, wait := awspkg.CreateInFlight(meta, now)
	if !inFlight {
		return nil
	}
	return fmt.Errorf("sandbox %s is still being created (status %q since %s); wait for the create to finish (watch /aws/lambda/<prefix>-create-handler for \"created successfully\") and destroy again. A create that died stops blocking after %s",
		sandboxID, meta.Status, meta.CreatedAt.Local().Format("3:04PM"), wait.Round(time.Second))
}
