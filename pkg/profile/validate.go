package profile

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/goccy/go-yaml"
	jschema "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/whereiskurt/klanker-maker/pkg/netpolicy"
)

// ValidationError represents a single validation failure with a JSON path and message.
// The Error() method produces the "path: message" format required by the CI and logging pipeline.
type ValidationError struct {
	// Path is the JSON path to the invalid field (e.g. "spec.runtime.substrate").
	Path string
	// Message describes what is wrong with the value at Path.
	Message string
	// IsWarning marks non-blocking findings. Phase 63 introduces this for
	// semantic rules that flag no-op combinations (e.g. perSandbox without
	// slackEnabled). km validate prints warnings to stderr with a WARN: prefix
	// but does not flip the anyFailed flag for them.
	IsWarning bool
}

// Error implements the error interface. Returns "path: message" format.
func (e ValidationError) Error() string {
	if e.Path == "" {
		return e.Message
	}
	return fmt.Sprintf("%s: %s", e.Path, e.Message)
}

// Validate runs both schema validation and semantic validation against raw YAML bytes.
// Schema validation checks structural correctness against the JSON Schema.
// Semantic validation checks logical consistency (e.g. TTL > idleTimeout).
//
// Returns a slice of ValidationError. An empty slice means the profile is fully valid.
func Validate(raw []byte) []ValidationError {
	var errs []ValidationError
	errs = append(errs, ValidateSchema(raw)...)

	// Only run semantic checks if schema validation passed
	// (semantic checks assume well-formed data)
	if len(errs) == 0 {
		p, err := Parse(raw)
		if err != nil {
			errs = append(errs, ValidationError{
				Path:    "",
				Message: fmt.Sprintf("failed to parse profile for semantic validation: %v", err),
			})
			return errs
		}
		errs = append(errs, ValidateSemantic(p)...)
	} else {
		// Still attempt semantic validation if parse succeeds — structural errors
		// and semantic errors can coexist.
		p, err := Parse(raw)
		if err == nil {
			errs = append(errs, ValidateSemantic(p)...)
		}
	}

	return errs
}

// ValidateSchema validates raw YAML bytes against the embedded JSON Schema Draft 2020-12.
// It converts YAML to JSON internally before validation.
//
// Returns a slice of ValidationError describing any schema violations.
// Field paths use JSON path format (e.g. "spec.runtime.substrate").
func ValidateSchema(raw []byte) []ValidationError {
	// Step 1: YAML -> Go any via goccy/go-yaml
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return []ValidationError{{
			Path:    "",
			Message: fmt.Sprintf("YAML parse error: %v", err),
		}}
	}

	// Step 2: Go any -> JSON bytes -> any (for jsonschema)
	jsonBytes, err := json.Marshal(doc)
	if err != nil {
		return []ValidationError{{
			Path:    "",
			Message: fmt.Sprintf("failed to convert YAML to JSON: %v", err),
		}}
	}

	var jsonDoc any
	if err := json.Unmarshal(jsonBytes, &jsonDoc); err != nil {
		return []ValidationError{{
			Path:    "",
			Message: fmt.Sprintf("failed to re-parse JSON: %v", err),
		}}
	}

	// Step 3: Validate against compiled schema
	schema := Schema()
	validationErr := schema.Validate(jsonDoc)
	if validationErr == nil {
		return nil
	}

	// Step 4: Convert schema ValidationError tree to our ValidationError slice
	schErr, ok := validationErr.(*jschema.ValidationError)
	if !ok {
		return []ValidationError{{
			Path:    "",
			Message: validationErr.Error(),
		}}
	}

	return flattenSchemaErrors(schErr)
}

// flattenSchemaErrors recursively walks the ValidationError tree produced by
// santhosh-tekuri/jsonschema/v6 and returns a flat slice of ValidationError
// values with JSON-path-formatted paths.
func flattenSchemaErrors(e *jschema.ValidationError) []ValidationError {
	var errs []ValidationError

	if len(e.Causes) == 0 {
		// Leaf error — extract path and message from BasicOutput
		output := e.BasicOutput()
		errs = append(errs, extractOutputErrors(output)...)
	} else {
		for _, cause := range e.Causes {
			errs = append(errs, flattenSchemaErrors(cause)...)
		}
	}

	// Deduplicate identical errors
	return deduplicateErrors(errs)
}

// extractOutputErrors converts an OutputUnit tree to ValidationError slice.
func extractOutputErrors(unit *jschema.OutputUnit) []ValidationError {
	var errs []ValidationError

	if !unit.Valid && unit.Error != nil {
		path := jsonPointerToPath(unit.InstanceLocation)
		msg := unit.Error.String()
		if msg == "" {
			msg = fmt.Sprintf("validation failed at %s", unit.KeywordLocation)
		}
		errs = append(errs, ValidationError{
			Path:    path,
			Message: msg,
		})
	}

	for i := range unit.Errors {
		errs = append(errs, extractOutputErrors(&unit.Errors[i])...)
	}

	return errs
}

// jsonPointerToPath converts a JSON Pointer (e.g. "/spec/runtime/substrate")
// to a dot-notation path (e.g. "spec.runtime.substrate").
// Array indices are preserved: "/spec/network/egress/allowedDNSSuffixes/0" -> "spec.network.egress.allowedDNSSuffixes[0]"
func jsonPointerToPath(ptr string) string {
	if ptr == "" || ptr == "/" {
		return ""
	}

	// Strip leading slash
	ptr = strings.TrimPrefix(ptr, "/")

	parts := strings.Split(ptr, "/")
	var result []string
	for i, part := range parts {
		if part == "" {
			continue
		}
		// Check if it's a numeric index
		isIndex := true
		for _, c := range part {
			if c < '0' || c > '9' {
				isIndex = false
				break
			}
		}
		if isIndex && i > 0 {
			// Append as array index notation to previous part
			if len(result) > 0 {
				result[len(result)-1] = result[len(result)-1] + "[" + part + "]"
				continue
			}
		}
		result = append(result, part)
	}

	return strings.Join(result, ".")
}

// deduplicateErrors removes duplicate ValidationError entries.
func deduplicateErrors(errs []ValidationError) []ValidationError {
	seen := make(map[string]struct{})
	var result []ValidationError
	for _, e := range errs {
		key := e.Path + "|" + e.Message
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			result = append(result, e)
		}
	}
	return result
}

// ValidateSemantic checks logical consistency constraints on a parsed SandboxProfile.
// These are constraints that cannot be expressed in JSON Schema alone.
//
// Returns a slice of ValidationError. An empty slice means no semantic violations.
func ValidateSemantic(p *SandboxProfile) []ValidationError {
	var errs []ValidationError

	// Rule 0: "*" in a deny list is legal — it seals the sandbox — but is
	// almost always someone reaching for a wildcard placeholder rather than a
	// kill switch. Warn so it is a deliberate choice, but never block.
	// Ordered, not a map, so km validate prints the same order every run.
	denyLists := []struct {
		path string
		list []string
	}{
		{"spec.network.egress.deniedDNSSuffixes", p.Spec.Network.Egress.DeniedDNSSuffixes},
		{"spec.network.egress.deniedHosts", p.Spec.Network.Egress.DeniedHosts},
	}
	for _, dl := range denyLists {
		if slices.Contains(dl.list, "*") {
			errs = append(errs, ValidationError{
				Path:      dl.path,
				Message:   `"*" denies ALL egress, overriding every allow entry — use an explicit suffix unless you intend to seal the sandbox`,
				IsWarning: true,
			})
		}
	}

	// spec.otp.secrets buys ssm:GetParameter/DeleteParameter + KMS on exactly
	// those paths (ec2spot v1.8.0), so a wildcard or whitespace in an entry is
	// granted nothing and the boot-time read fails. Warn, never block.
	if p.Spec.OTP != nil {
		for i, s := range p.Spec.OTP.Secrets {
			if strings.Contains(s, "*") || strings.IndexFunc(s, unicode.IsSpace) >= 0 {
				errs = append(errs, ValidationError{
					Path:      fmt.Sprintf("spec.otp.secrets[%d]", i),
					Message:   fmt.Sprintf("%q: the role grant is exact-path; wildcards are not granted (and whitespace never matches a parameter name)", s),
					IsWarning: true,
				})
			}
		}
	}

	// Rule 1: TTL must not be shorter than idleTimeout.
	// TTL="" or "0" means no auto-destroy (--ttl 0 sentinel); skip TTL >= idle check.
	if p.Spec.Lifecycle.TTL != "" && p.Spec.Lifecycle.TTL != "0" && p.Spec.Lifecycle.IdleTimeout != "" {
		ttl, ttlErr := parseDuration(p.Spec.Lifecycle.TTL)
		idle, idleErr := parseDuration(p.Spec.Lifecycle.IdleTimeout)
		if ttlErr == nil && idleErr == nil {
			if ttl < idle {
				errs = append(errs, ValidationError{
					Path:    "spec.lifecycle.ttl",
					Message: fmt.Sprintf("ttl (%s) must not be shorter than idleTimeout (%s)", p.Spec.Lifecycle.TTL, p.Spec.Lifecycle.IdleTimeout),
				})
			}
		}
	}

	// Rule 1b: maxLifetime must not be shorter than ttl.
	// maxLifetime caps how far km extend can push expiry (createdAt+maxLifetime).
	// A cap below the initial ttl would make a sandbox un-extendable from the moment
	// it boots, which is never what an operator means — the cap exists to bound
	// extension, not to contradict the ttl the same profile just asked for.
	// TTL="" or "0" means no auto-destroy; there is nothing to compare against.
	if p.Spec.Lifecycle.MaxLifetime != "" && p.Spec.Lifecycle.TTL != "" && p.Spec.Lifecycle.TTL != "0" {
		maxLife, maxErr := parseDuration(p.Spec.Lifecycle.MaxLifetime)
		ttl, ttlErr := parseDuration(p.Spec.Lifecycle.TTL)
		if maxErr == nil && ttlErr == nil && maxLife < ttl {
			errs = append(errs, ValidationError{
				Path:    "spec.lifecycle.maxLifetime",
				Message: fmt.Sprintf("maxLifetime (%s) must not be shorter than ttl (%s) — the sandbox could never be extended", p.Spec.Lifecycle.MaxLifetime, p.Spec.Lifecycle.TTL),
			})
		}
	}

	// Rule 2: substrate must be ec2, ecs, or docker (belt-and-suspenders — schema also checks this)
	substrate := p.Spec.Runtime.Substrate
	if substrate != "" && substrate != "ec2" && substrate != "ecs" && substrate != "docker" {
		errs = append(errs, ValidationError{
			Path:    "spec.runtime.substrate",
			Message: fmt.Sprintf("substrate %q is not supported; must be one of: ec2, ecs, docker", substrate),
		})
	}

	// Rule 3: spot is valid on both substrates
	// EC2: spot instance request; ECS: FARGATE_SPOT capacity provider

	// Rule 4: enforcement must be proxy, ebpf, or both (belt-and-suspenders — schema enum also checks this)
	enforcement := p.Spec.Network.Enforcement
	if enforcement != "" && enforcement != "proxy" && enforcement != "ebpf" && enforcement != "both" {
		errs = append(errs, ValidationError{
			Path:    "spec.network.enforcement",
			Message: fmt.Sprintf("enforcement %q is not supported; must be one of: proxy, ebpf, both", enforcement),
		})
	}

	// Rule: hibernation requires rootVolumeSize > instance RAM.
	// AWS dumps RAM to the root EBS volume on suspend; if the volume is too
	// small RunInstances rejects the launch with InvalidParameterCombination,
	// long after km validate / km create has already accepted the profile.
	// Caught here so the failure surfaces at validation time.
	//
	// Skips silently when:
	//   - hibernation is off,
	//   - instance type isn't in the RAM table (fail open — see instance_ram.go),
	//   - rootVolumeSize is 0 (AMI default; we can't know the default at
	//     semantic-validation time without an AWS API call).
	if p.Spec.Runtime.Hibernation && p.Spec.Runtime.RootVolumeSize > 0 {
		if ramGiB, ok := instanceRAMGiB(p.Spec.Runtime.InstanceType); ok {
			if p.Spec.Runtime.RootVolumeSize <= ramGiB {
				errs = append(errs, ValidationError{
					Path: "spec.runtime.rootVolumeSize",
					Message: fmt.Sprintf(
						"rootVolumeSize=%d GiB is too small for hibernation on %s (%d GiB RAM); AWS dumps RAM to the root EBS volume on suspend. Increase rootVolumeSize to at least %d GiB (RAM + headroom for OS/workspace)",
						p.Spec.Runtime.RootVolumeSize, p.Spec.Runtime.InstanceType, ramGiB, ramGiB+8),
				})
			}
		}
	}

	// Rule: an explicit swapSize must fit an explicit rootVolumeSize, beside the
	// RAM image when hibernating. The default is not checked: the bootstrap
	// shrinks or skips it, but a number the operator wrote should not be dropped
	// silently. Borderline sizes still pass here and are shrunk at boot.
	if swap, root := p.Spec.Runtime.SwapSize, p.Spec.Runtime.RootVolumeSize; swap != nil && *swap > 0 && root > 0 {
		need, why := *swap, ""
		if p.Spec.Runtime.Hibernation {
			if ramGiB, ok := instanceRAMGiB(p.Spec.Runtime.InstanceType); ok {
				need += ramGiB
				why = fmt.Sprintf(" plus the %d GiB hibernation image", ramGiB)
			}
		}
		if need >= root {
			errs = append(errs, ValidationError{
				Path: "spec.runtime.swapSize",
				Message: fmt.Sprintf(
					"swapSize=%d GB%s does not fit on rootVolumeSize=%d GB. Lower swapSize or increase rootVolumeSize to at least %d GB",
					*swap, why, root, need+8),
			})
		}
	}

	// Rule 5: eBPF enforcement is EC2-only in Phase 40 — warn when requested on non-EC2 substrates
	if enforcement == "ebpf" || enforcement == "both" {
		switch substrate {
		case "ecs":
			errs = append(errs, ValidationError{
				Path:    "spec.network.enforcement",
				Message: "eBPF enforcement is EC2-only; ECS substrate uses proxy enforcement regardless",
			})
		case "docker":
			errs = append(errs, ValidationError{
				Path:    "spec.network.enforcement",
				Message: "eBPF enforcement is EC2-only in Phase 40; Docker substrate uses proxy enforcement regardless",
			})
		}
	}

	// Phase 63/67/68/72 — Slack notification validation (SLCK-01).
	// Phase 92 (Wave 2): reads moved from spec.cli.notifySlack* to the structured
	// spec.notification.slack.* block. Every read below is nil-safe through the
	// notification → slack chain (the block is optional per locked decision).
	if p.Spec.Notification != nil && p.Spec.Notification.Slack != nil {
		slack := p.Spec.Notification.Slack

		perSandbox := slack.PerSandbox != nil && *slack.PerSandbox
		override := slack.ChannelOverride
		slackOn := slack.Enabled != nil && *slack.Enabled

		// Email default true (Phase 62 backward compat): nil email block or nil
		// enabled both mean enabled.
		emailOn := true
		if p.Spec.Notification.Email != nil && p.Spec.Notification.Email.Enabled != nil {
			emailOn = *p.Spec.Notification.Email.Enabled
		}

		// Rule S1 (error): perSandbox AND override → mutually exclusive.
		if perSandbox && override != "" {
			errs = append(errs, ValidationError{
				Path:    "spec.notification.slack",
				Message: "notification.slack.perSandbox: true and notification.slack.channelOverride are mutually exclusive — choose one",
			})
		}

		// Rule S2 (warning): perSandbox without slack.enabled → no-op.
		if perSandbox && slack.Enabled != nil && !*slack.Enabled {
			errs = append(errs, ValidationError{
				Path:      "spec.notification.slack.perSandbox",
				Message:   "notification.slack.perSandbox: true has no effect when notification.slack.enabled is false",
				IsWarning: true,
			})
		}

		// Rule S3 (warning): archiveOnDestroy set without perSandbox → no-op.
		if slack.ArchiveOnDestroy != nil && !perSandbox {
			errs = append(errs, ValidationError{
				Path:      "spec.notification.slack.archiveOnDestroy",
				Message:   "notification.slack.archiveOnDestroy is only meaningful when notification.slack.perSandbox: true",
				IsWarning: true,
			})
		}

		// Rule S-private (warning, Phase 118): private:true without perSandbox is a
		// no-op — no per-sandbox channel is created to make private.
		if slack.Private && !perSandbox {
			errs = append(errs, ValidationError{
				Path:      "spec.notification.slack.private",
				Message:   "notification.slack.private: true has no effect when notification.slack.perSandbox is not true (no per-sandbox channel is created)",
				IsWarning: true,
			})
		}

		// Rule S-allow (warning, Phase 118): inbound.allow non-empty without
		// perSandbox is a no-op — the per-sandbox DDB row is not written for
		// shared-channel sandboxes, so the per-sandbox allow list is never consulted.
		if slack.Inbound != nil && len(slack.Inbound.Allow) > 0 && !perSandbox {
			errs = append(errs, ValidationError{
				Path:      "spec.notification.slack.inbound.allow",
				Message:   "notification.slack.inbound.allow has no effect when notification.slack.perSandbox is not true (per-sandbox allow requires an inbound queue)",
				IsWarning: true,
			})
		}

		// Rule S-threadbypass (warnings, 2026-10-16): threadBypass:false only
		// changes anything when mention-only is in effect for the sandbox.
		if slack.Inbound != nil && slack.Inbound.ThreadBypass != nil && !*slack.Inbound.ThreadBypass {
			switch {
			case slack.Inbound.MentionOnly != nil && !*slack.Inbound.MentionOnly:
				errs = append(errs, ValidationError{
					Path:      "spec.notification.slack.inbound.threadBypass",
					Message:   "notification.slack.inbound.threadBypass: false has no effect when notification.slack.inbound.mentionOnly is false (nothing requires a mention)",
					IsWarning: true,
				})
			case slack.Inbound.MentionOnly == nil:
				errs = append(errs, ValidationError{
					Path:      "spec.notification.slack.inbound.threadBypass",
					Message:   "notification.slack.inbound.threadBypass: false takes effect only when mention-only is in effect; mentionOnly is unset here, so the install-level slack.mention_only (or the channel-mode default) decides",
					IsWarning: true,
				})
			}
		}

		// Rule S-allowemails (2026-10-17): an empty list is an error (it would read
		// as "nobody" to one reader and "fall back" to another — make the author
		// omit it), and every entry must be an exact address or exactly *@<domain>.
		if slack.Inbound != nil && slack.Inbound.AllowEmails != nil {
			if len(slack.Inbound.AllowEmails) == 0 {
				errs = append(errs, ValidationError{
					Path:    "spec.notification.slack.inbound.allowEmails",
					Message: "notification.slack.inbound.allowEmails is empty; omit the field to use the install-level email list",
				})
			}
			for _, e := range slack.Inbound.AllowEmails {
				if err := validateInboundEmailEntry(e); err != nil {
					errs = append(errs, ValidationError{
						Path:    "spec.notification.slack.inbound.allowEmails",
						Message: err.Error(),
					})
				}
			}
		}

		// Rule S-inbound-only (warnings, 2026-10-17): allowEmails and
		// reactQuietSeconds only affect inbound dispatch, mirroring S-threadbypass.
		if slack.Inbound != nil && (slack.Inbound.Enabled == nil || !*slack.Inbound.Enabled) {
			if len(slack.Inbound.AllowEmails) > 0 {
				errs = append(errs, ValidationError{
					Path:      "spec.notification.slack.inbound.allowEmails",
					Message:   "notification.slack.inbound.allowEmails has no effect without notification.slack.inbound.enabled: true",
					IsWarning: true,
				})
			}
			if slack.Inbound.ReactQuietSeconds != nil {
				errs = append(errs, ValidationError{
					Path:      "spec.notification.slack.inbound.reactQuietSeconds",
					Message:   "notification.slack.inbound.reactQuietSeconds has no effect without notification.slack.inbound.enabled: true",
					IsWarning: true,
				})
			}
		}

		// Rule S-maxconcurrency (warning, Phase 119): maxConcurrentThreads > 1 has no
		// effect without perSandbox:true AND inbound.enabled:true — the cap drives the
		// per-sandbox inbound poller, which only exists for a per-sandbox inbound queue.
		if slack.Inbound != nil && slack.Inbound.MaxConcurrentThreads != nil &&
			*slack.Inbound.MaxConcurrentThreads > 1 {
			if !perSandbox || slack.Inbound.Enabled == nil || !*slack.Inbound.Enabled {
				errs = append(errs, ValidationError{
					Path:      "spec.notification.slack.inbound.maxConcurrentThreads",
					Message:   "notification.slack.inbound.maxConcurrentThreads > 1 has no effect without notification.slack.perSandbox: true and notification.slack.inbound.enabled: true",
					IsWarning: true,
				})
			}
		}

		// Rule S3b: channelName is only meaningful for an auto-created per-sandbox
		// channel, and conflicts with a pinned override channel.
		if slack.ChannelName != "" {
			if override != "" {
				errs = append(errs, ValidationError{
					Path:    "spec.notification.slack.channelName",
					Message: "notification.slack.channelName and notification.slack.channelOverride are mutually exclusive — channelName names a NEW per-sandbox channel; channelOverride pins an existing one",
				})
			}
			if !perSandbox {
				errs = append(errs, ValidationError{
					Path:      "spec.notification.slack.channelName",
					Message:   "notification.slack.channelName is only meaningful when notification.slack.perSandbox: true",
					IsWarning: true,
				})
			}
		}

		// Rule S4 (error): channel ID regex. Belt-and-suspenders with the JSON schema pattern.
		if override != "" {
			ok, _ := regexp.MatchString(`^C[A-Z0-9]+$`, override)
			if !ok {
				errs = append(errs, ValidationError{
					Path:    "spec.notification.slack.channelOverride",
					Message: fmt.Sprintf("invalid Slack channel ID %q — must match ^C[A-Z0-9]+$", override),
				})
			}
		}

		// Rule S5 (warning): both channels off → no notification path.
		if !slackOn && !emailOn {
			errs = append(errs, ValidationError{
				Path:      "spec.notification",
				Message:   "notification.email.enabled: false and notification.slack.enabled: false — no notification channel will deliver",
				IsWarning: true,
			})
		}

		// Phase 67 — Slack inbound validation rules.
		inboundOn := slack.Inbound != nil && slack.Inbound.Enabled != nil && *slack.Inbound.Enabled
		if inboundOn {
			// Rule SI1 (error): inbound requires outbound Slack enabled.
			if !slackOn {
				errs = append(errs, ValidationError{
					Path:    "spec.notification.slack.inbound.enabled",
					Message: "notification.slack.inbound.enabled: true requires notification.slack.enabled: true",
				})
			}
			// Rule SI2 (error): inbound requires per-sandbox channel (1:1 routing).
			if !perSandbox {
				errs = append(errs, ValidationError{
					Path:    "spec.notification.slack.inbound.enabled",
					Message: "notification.slack.inbound.enabled: true requires notification.slack.perSandbox: true",
				})
			}
			// Rule SI3 (error): inbound incompatible with channel override (ambiguous routing).
			if override != "" {
				errs = append(errs, ValidationError{
					Path:    "spec.notification.slack.inbound.enabled",
					Message: "notification.slack.inbound.enabled: true is incompatible with notification.slack.channelOverride (channel→sandbox routing requires 1:1 mapping in v1)",
				})
			}
		}

		// Phase 68 — Slack transcript streaming validation rules.
		// Mirror Phase 67 inbound: same prerequisites (outbound Slack + per-sandbox)
		// and same incompatibility (channel override) — both flags require
		// audience-containment guarantees.
		transcriptOn := slack.Transcript != nil && slack.Transcript.Enabled != nil && *slack.Transcript.Enabled
		if transcriptOn {
			// Rule ST1 (error): transcript requires outbound Slack enabled.
			if !slackOn {
				errs = append(errs, ValidationError{
					Path:    "spec.notification.slack.transcript.enabled",
					Message: "notification.slack.transcript.enabled requires notification.slack.enabled",
				})
			}
			// Rule ST2 (error): transcript requires per-sandbox channel.
			if !perSandbox {
				errs = append(errs, ValidationError{
					Path:    "spec.notification.slack.transcript.enabled",
					Message: "notification.slack.transcript.enabled requires notification.slack.perSandbox",
				})
			}
			// Rule ST3 (error): transcript incompatible with channel override
			// (transcript audience must be operator-controlled — the per-sandbox
			// channel guarantees a known invitee list).
			if override != "" {
				errs = append(errs, ValidationError{
					Path:    "spec.notification.slack.transcript.enabled",
					Message: "notification.slack.transcript.enabled is incompatible with notification.slack.channelOverride (transcript audience must be operator-controlled)",
				})
			}
		}

		// Phase 72 — Slack invite-email validation rules.
		var inviteEmails []string
		if slack.Invites != nil {
			inviteEmails = slack.Invites.Emails
		}

		// Rule SE1 (error): invite-emails requires outbound Slack enabled.
		// Empty list is a no-op (does not require slack.enabled).
		if len(inviteEmails) > 0 && !slackOn {
			errs = append(errs, ValidationError{
				Path:    "spec.notification.slack.invites.emails",
				Message: "notification.slack.invites.emails requires notification.slack.enabled: true",
			})
		}
		// Rule SE2 (error): each entry must be a syntactically valid email.
		for i, e := range inviteEmails {
			if !emailLooksValid(e) {
				errs = append(errs, ValidationError{
					Path:    fmt.Sprintf("spec.notification.slack.invites.emails[%d]", i),
					Message: fmt.Sprintf("invalid email %q", e),
				})
			}
		}
	}

	// Phase 93 (Wave 2) DSK-03: Desktop semantic validation.
	// Guarded by IsDesktopEnabled — all rules are no-ops when desktop is disabled.
	errs = append(errs, validateDesktop(p)...)

	// Phase 87 SNAP-02: Layer 1 semantic validation for additionalSnapshots.
	errs = append(errs, validateAdditionalSnapshots(p)...)

	// km-volumes: onVolumeMismatch only governs additional volumes; set without
	// any, it is a dead field — warn rather than let the operator believe a
	// recovery policy is in force.
	if p.Spec.Runtime.OnVolumeMismatch != "" &&
		p.Spec.Runtime.AdditionalVolume == nil && len(p.Spec.Runtime.AdditionalSnapshots) == 0 {
		errs = append(errs, ValidationError{
			Path:      "spec.runtime.onVolumeMismatch",
			Message:   "set without additionalVolume or additionalSnapshots — km-volumes has nothing to apply it to; remove it or add a volume",
			IsWarning: true,
		})
	}

	// NOTE (mixed-mode now SUPPORTED): inlining a Claude settings.json via
	// execution.configFiles ALONGSIDE the typed spec.agent.claude block is no
	// longer a hard error. The Wave-5 synthesizer deep-merges its typed output
	// (permissions.allow/deny, trustedDirectories) ON TOP of the inlined file
	// (see compiler.mergeSynthesizedClaudeSettings) — typed keys win on collision,
	// while operator keys the synthesizer does not own (enabledPlugins, env, model,
	// …) are preserved. The old VC-6 rejection caused silent data loss whenever a
	// typed field was set, and left no way to express enabledPlugins under typed
	// tool gating, so it was lifted.

	// Phase 89 SOPS-02: spec.secrets.sopsFile must end with .enc.yaml (offline check).
	// File existence and sops: block presence are layered on by callers
	// (km validate / km create) via ValidateSopsBundleFile — ValidateSemantic
	// itself does NOT touch the filesystem.
	if p.Spec.Secrets != nil && p.Spec.Secrets.SopsFile != "" {
		if !strings.HasSuffix(p.Spec.Secrets.SopsFile, ".enc.yaml") {
			errs = append(errs, ValidationError{
				Path:    "spec.secrets.sopsFile",
				Message: fmt.Sprintf("sopsFile %q must end with .enc.yaml (SOPS-encrypted bundles must follow the .enc.yaml naming convention so they can be .gitignore'd)", p.Spec.Secrets.SopsFile),
			})
		}
	}

	// Rule secrets-grants (warning, Phase 133): grants without a bundle is inert —
	// there is nothing to grant.
	if p.Spec.Secrets != nil && len(p.Spec.Secrets.Grants) > 0 && p.Spec.Secrets.SopsFile == "" {
		errs = append(errs, ValidationError{
			Path:      "spec.secrets.grants",
			Message:   "spec.secrets.grants has no effect when spec.secrets.sopsFile is empty (there is no bundle to grant from)",
			IsWarning: true,
		})
	}

	// Phase 121 Plan 03 (PROF-01): spec.limits semantic validation.
	// The JSON schema enforces minimum:1 on the integer fields and the onBreach enum;
	// this belt-and-suspenders check catches the same constraints at the typed level
	// (mirrors the eBPF enforcement rule style above).
	errs = append(errs, validateLimits(p)...)

	// Wiz sensor phase: allowedSecretPaths entries are compiled into the
	// sandbox role's ssm:GetParameter grant, so the prefix-relative rule is a
	// security guard — see pkg/profile/secretpath.go.
	errs = append(errs, ValidateSecretPaths(p.Spec.IAM.AllowedSecretPaths)...)

	// Phase 126: spec.runtime.launchAccount and spec.network.privateSubnet are
	// mutually exclusive — a linked cross-account launch has no NAT-gateway
	// concept, so private-subnet placement is unsupported there. This check
	// needs no external config (unlike the unknown-link-name check, which lives
	// in internal/app/cmd because it needs *config.Config — see
	// ValidateLaunchAccountLink) and therefore belongs here.
	if p.Spec.Runtime.LaunchAccount != "" && p.Spec.Network.PrivateSubnet {
		errs = append(errs, ValidationError{
			Path:    "spec.runtime.launchAccount",
			Message: "spec.runtime.launchAccount and spec.network.privateSubnet are mutually exclusive: a linked launch account has no NAT-gateway concept, so private-subnet placement is unsupported there — drop one of the two fields",
		})
	}

	// Phase 127 Plan 04: spec.network.mitm.intercepts semantic validation —
	// the five locked errors and three locked warnings. A no-op when the
	// profile declares no mitm block at all.
	errs = append(errs, validateMITMIntercepts(p)...)

	errs = append(errs, validateInitCommandAWSCalls(p)...)

	return errs
}

// mitmNamePattern mirrors the JSON schema's name pattern for MITM
// intercepts (^[a-z0-9][a-z0-9-]*$). Duplicated here — not derived from the
// schema — because ValidateSemantic needs a plain regexp value at runtime,
// matching the belt-and-suspenders convention Rule 2/Rule 4 above already
// establish for constraints the schema also enforces.
var mitmNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// mitmReservedHosts lists platform-owned hosts an intercept can never win
// against: a live platform handler (Bedrock/Anthropic/OpenAI metering, the
// GitHub repo filter) is registered ahead of any operator intercept and
// always answers first — see isPlatformOwnedHost in
// sidecars/http-proxy/httpproxy/intercept.go, the runtime enforcement of
// exactly this guarantee. Ordered, not a map, matching Rule 0's "same
// output every run" convention. Each entry's source file is noted next to
// it so a future change to that sidecar's regex has a visible counterpart
// here. The bedrock-runtime family (any region) is matched separately by
// isBedrockRuntimeHost, since it is a prefix/suffix pattern, not an exact
// host.
var mitmReservedHosts = []string{
	"api.anthropic.com",              // sidecars/http-proxy/httpproxy/proxy.go anthropicHostRegex
	"api.openai.com",                 // sidecars/http-proxy/httpproxy/openai.go openaiHostRegex
	"github.com",                     // sidecars/http-proxy/httpproxy/github.go githubHostsRegex
	"api.github.com",                 // sidecars/http-proxy/httpproxy/github.go githubHostsRegex
	"raw.githubusercontent.com",      // sidecars/http-proxy/httpproxy/github.go githubHostsRegex
	"codeload.githubusercontent.com", // sidecars/http-proxy/httpproxy/github.go githubHostsRegex
}

// isBedrockRuntimeHost reports whether host is a bedrock-runtime endpoint in
// any AWS region, matched by prefix and suffix (not a regex — pkg/profile
// must not import sidecars/http-proxy, so this is a hand-maintained mirror
// of bedrockHostRegex in sidecars/http-proxy/httpproxy/proxy.go). Requires a
// non-empty region segment between the prefix and suffix, matching the
// original regex's ".+" requirement — "bedrock-runtime.amazonaws.com" (no
// region) does not match.
func isBedrockRuntimeHost(host string) bool {
	const prefix = "bedrock-runtime."
	const suffix = ".amazonaws.com"
	if !strings.HasPrefix(host, prefix) || !strings.HasSuffix(host, suffix) {
		return false
	}
	if len(host) < len(prefix)+len(suffix) {
		return false
	}
	region := host[len(prefix) : len(host)-len(suffix)]
	return region != ""
}

// isMITMReservedHost reports whether host (already normalised via
// mitmBareHost) overlaps a platform-reserved host.
func isMITMReservedHost(host string) bool {
	return slices.Contains(mitmReservedHosts, host) || isBedrockRuntimeHost(host)
}

// mitmBareHost lower-cases h and strips a leading "." — a leading dot in an
// intercept's hosts entry means "apex + subdomains" (the same convention as
// allowedHosts/allowedDNSSuffixes); the bare form is what the
// reserved-host, denied-host, and DNS-coverage checks compare against.
func mitmBareHost(h string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// hostCoveredByDNSSuffixes reports whether host is covered by suffixes using
// the same leading-dot / exact / "*" semantics as
// spec.network.egress.allowedDNSSuffixes (IsHostAllowed in
// sidecars/http-proxy/httpproxy/proxy.go — mirrored in miniature here
// rather than imported, since pkg/profile must not import a sidecar
// package). host is expected to already be normalised via mitmBareHost.
func hostCoveredByDNSSuffixes(host string, suffixes []string) bool {
	for _, s := range suffixes {
		s = strings.ToLower(s)
		if s == "*" {
			return true
		}
		if after, ok := strings.CutPrefix(s, "."); ok {
			if host == after || strings.HasSuffix(host, s) {
				return true
			}
		} else if host == s {
			return true
		}
	}
	return false
}

// mitmPath returns the operator-facing path for the intercept at index i
// with the given name: spec.network.mitm.intercepts[<name>] when the name
// can identify the entry, spec.network.mitm.intercepts[<index>] when it
// can't — an empty or malformed name is exactly the case where the name
// cannot identify the entry, which is also the condition the name-pattern
// error below fires on, so a malformed-name entry's own error and every
// other error on that entry point at consistent paths.
func mitmPath(name string, i int) string {
	if name == "" || !mitmNamePattern.MatchString(name) {
		return fmt.Sprintf("spec.network.mitm.intercepts[%d]", i)
	}
	return fmt.Sprintf("spec.network.mitm.intercepts[%s]", name)
}

// validateMITMIntercepts enforces the Phase 127 Plan 04 locked errors and
// warnings for spec.network.mitm.intercepts. A no-op when the profile
// declares no mitm block (nil/empty ProfileIntercepts).
//
// Name and duplicate checks run against the FULL, uncollapsed list — a
// malformed name must be caught whether or not the rule is enabled, and
// DuplicateInterceptNames has nothing left to look at after a by-name
// collapse. Hosts/action/redirect/status checks run only against
// EnabledIntercepts (collapsed, enabled-only) — a disabled override entry
// (name + enabled:false) legitimately carries neither hosts nor action, and
// holding it to these rules would make the phase's headline disable path
// unusable.
func validateMITMIntercepts(p *SandboxProfile) []ValidationError {
	all := ProfileIntercepts(p)
	if len(all) == 0 {
		return nil
	}

	var errs []ValidationError

	// --- Name + duplicate checks: full, uncollapsed list ---
	for i, ic := range all {
		if ic.Name == "" || !mitmNamePattern.MatchString(ic.Name) {
			errs = append(errs, ValidationError{
				Path:    fmt.Sprintf("spec.network.mitm.intercepts[%d]", i),
				Message: fmt.Sprintf("name %q must be non-empty and match ^[a-z0-9][a-z0-9-]*$", ic.Name),
			})
		}
	}
	for _, name := range DuplicateInterceptNames(all) {
		errs = append(errs, ValidationError{
			Path: fmt.Sprintf("spec.network.mitm.intercepts[%s]", name),
			Message: fmt.Sprintf(
				"two intercepts named %q have different hosts/action in this file — that can only be a typo; restating the same name in a leaf that extends a fragment, to override or disable it, is the supported path and is not flagged",
				name),
		})
	}

	// --- Hosts/action/redirect/status + overlap warnings: enabled, collapsed list only ---
	deniedList := append(append([]string{}, p.Spec.Network.Egress.DeniedHosts...), p.Spec.Network.Egress.DeniedDNSSuffixes...)
	ebpfActive := p.Spec.Network.Enforcement == "ebpf" || p.Spec.Network.Enforcement == "both"
	allowedDNS := p.Spec.Network.Egress.AllowedDNSSuffixes

	for i, ic := range EnabledIntercepts(all) {
		path := mitmPath(ic.Name, i)

		if len(ic.Hosts) == 0 {
			errs = append(errs, ValidationError{
				Path:    path + ".hosts",
				Message: "an enabled intercept must declare at least one host in hosts",
			})
		}

		switch {
		case ic.Action == nil:
			errs = append(errs, ValidationError{
				Path:    path + ".action",
				Message: "an enabled intercept must declare exactly one action: redirect or respond",
			})
		case ic.Action.Redirect != "" && ic.Action.Respond != nil:
			errs = append(errs, ValidationError{
				Path:    path + ".action",
				Message: "action must declare exactly one of redirect or respond, not both",
			})
		case ic.Action.Redirect == "" && ic.Action.Respond == nil:
			errs = append(errs, ValidationError{
				Path:    path + ".action",
				Message: "action must declare exactly one of redirect or respond",
			})
		case ic.Action.Redirect != "":
			u, err := url.Parse(ic.Action.Redirect)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				errs = append(errs, ValidationError{
					Path:    path + ".action.redirect",
					Message: fmt.Sprintf("redirect %q must be an absolute URL with an http or https scheme", ic.Action.Redirect),
				})
			}
		case ic.Action.Respond != nil:
			status := ic.Action.Respond.Status
			if status < 100 || status > 599 {
				errs = append(errs, ValidationError{
					Path:    path + ".action.respond.status",
					Message: fmt.Sprintf("respond.status %d must be between 100 and 599", status),
				})
			}
		}

		// --- Warnings: the rule is legal, but is dead at runtime ---
		var reservedHits, deniedHits, dnsHits []string
		for _, h := range ic.Hosts {
			bare := mitmBareHost(h)
			if isMITMReservedHost(bare) {
				reservedHits = append(reservedHits, h)
			}
			if len(deniedList) > 0 && netpolicy.Match(h, deniedList) {
				deniedHits = append(deniedHits, h)
			}
			if ebpfActive && !hostCoveredByDNSSuffixes(bare, allowedDNS) {
				dnsHits = append(dnsHits, h)
			}
		}
		if len(reservedHits) > 0 {
			errs = append(errs, ValidationError{
				Path: path + ".hosts",
				Message: fmt.Sprintf(
					"host(s) %s are platform-reserved (Anthropic/OpenAI/Bedrock metering or the GitHub repo filter) — the platform handler is registered ahead of any intercept and always wins, so this rule will never fire; remove it or target a different host",
					strings.Join(reservedHits, ", ")),
				IsWarning: true,
			})
		}
		if len(deniedHits) > 0 {
			errs = append(errs, ValidationError{
				Path: path + ".hosts",
				Message: fmt.Sprintf(
					"host(s) %s are also matched by spec.network.egress.deniedHosts/deniedDNSSuffixes — the deny gate answers first, so this rule will never fire",
					strings.Join(deniedHits, ", ")),
				IsWarning: true,
			})
		}
		if len(dnsHits) > 0 {
			errs = append(errs, ValidationError{
				Path: path + ".hosts",
				Message: fmt.Sprintf(
					"host(s) %s are not covered by spec.network.egress.allowedDNSSuffixes under enforcement: %s — the enforcer's own resolver will never resolve them, so this rule will never fire; add the host to allowedDNSSuffixes or switch enforcement to proxy",
					strings.Join(dnsHits, ", "), p.Spec.Network.Enforcement),
				IsWarning: true,
			})
		}
	}

	return errs
}

// validateLimits enforces Phase 121 semantic rules for spec.limits.
// All rules are no-ops when spec.limits is nil (dormant by default).
//
// Rules:
//   - onBreach must be one of {"warn","block","freeze"} or empty (defaults to "warn")
//   - lifetime/perHour/perDay must be >= 0 when set (pointer non-nil); 0 is a
//     valid hard-deny floor (trips on the first attempt). Negatives rejected.
func validateLimits(p *SandboxProfile) []ValidationError {
	if p.Spec.Limits == nil {
		return nil
	}

	var errs []ValidationError

	type actionEntry struct {
		name string
		spec *ActionLimitSpec
	}
	actions := []actionEntry{
		{"github_pr", p.Spec.Limits.GithubPR},
		{"github_comment", p.Spec.Limits.GithubComment},
		{"github_review", p.Spec.Limits.GithubReview},
		{"email_send", p.Spec.Limits.EmailSend},
		{"slack_post", p.Spec.Limits.SlackPost},
		{"h1_comment", p.Spec.Limits.H1Comment},
	}

	validOnBreach := map[string]bool{"warn": true, "block": true, "freeze": true}

	for _, a := range actions {
		if a.spec == nil {
			continue
		}
		base := "spec.limits." + a.name

		// onBreach must be empty (defaults to "warn") or one of the three valid values.
		if a.spec.OnBreach != "" && !validOnBreach[a.spec.OnBreach] {
			errs = append(errs, ValidationError{
				Path:    base + ".onBreach",
				Message: fmt.Sprintf("onBreach %q is not valid; must be one of: warn, block, freeze", a.spec.OnBreach),
			})
		}

		// lifetime, perHour, perDay must be >= 0 when set. Zero is a valid
		// hard-deny floor (count > 0 trips on the first attempt — a hard deny
		// under onBreach:block/freeze, a tripwire alert under the default warn).
		// Negative values are nonsensical and rejected.
		if a.spec.Lifetime != nil && *a.spec.Lifetime < 0 {
			errs = append(errs, ValidationError{
				Path:    base + ".lifetime",
				Message: fmt.Sprintf("lifetime %d must be >= 0 when set", *a.spec.Lifetime),
			})
		}
		if a.spec.PerHour != nil && *a.spec.PerHour < 0 {
			errs = append(errs, ValidationError{
				Path:    base + ".perHour",
				Message: fmt.Sprintf("perHour %d must be >= 0 when set", *a.spec.PerHour),
			})
		}
		if a.spec.PerDay != nil && *a.spec.PerDay < 0 {
			errs = append(errs, ValidationError{
				Path:    base + ".perDay",
				Message: fmt.Sprintf("perDay %d must be >= 0 when set", *a.spec.PerDay),
			})
		}
	}

	return errs
}

// rawAMIIDPatternLocal matches a raw EC2 AMI ID: "ami-" followed by 8-17 lowercase hex chars.
// Copied locally from pkg/compiler/service_hcl.go (IsRawAMIID) to avoid an import cycle:
// pkg/profile must not import pkg/compiler (compiler imports profile). Phase 93.
var rawAMIIDPatternLocal = regexp.MustCompile(`^ami-[0-9a-f]{8,17}$`)

// validateDesktop enforces Phase 93 DSK-03 semantic rules for spec.runtime.desktop.
// All rules are no-ops when IsDesktopEnabled returns false.
//
// Rules:
//   - mode must be "kiosk" or "full" (empty defaults to "kiosk" → valid)
//   - each browser must be in {firefox, chromium, chrome, brave}
//   - when mode == kiosk, browsers must be non-empty
//   - geometry, if set, must match ^[0-9]+x[0-9]+$ (lowercase x)
//   - AMI must be ubuntu family: ubuntu- prefix → OK; raw AMI ID → WARN (cannot verify offline);
//     known non-Ubuntu slug or empty (defaults to AL2023) → hard ERROR
func validateDesktop(p *SandboxProfile) []ValidationError {
	if !IsDesktopEnabled(p.Spec.Runtime.Desktop) {
		return nil
	}
	d := p.Spec.Runtime.Desktop
	var errs []ValidationError

	// --- Mode validation ---
	resolvedMode := d.Mode
	if resolvedMode == "" {
		resolvedMode = "kiosk" // empty defaults to kiosk — valid
	}
	if resolvedMode != "kiosk" && resolvedMode != "full" {
		errs = append(errs, ValidationError{
			Path:    "spec.runtime.desktop.mode",
			Message: fmt.Sprintf("desktop.mode %q is not supported; must be one of: kiosk, full", d.Mode),
		})
	}

	// --- Browsers validation ---
	validBrowsers := map[string]bool{
		"firefox":  true,
		"chromium": true,
		"chrome":   true,
		"brave":    true,
	}
	for i, b := range d.Browsers {
		if !validBrowsers[b] {
			errs = append(errs, ValidationError{
				Path:    fmt.Sprintf("spec.runtime.desktop.browsers[%d]", i),
				Message: fmt.Sprintf("browser %q is not supported; must be one of: firefox, chromium, chrome, brave", b),
			})
		}
	}
	// kiosk requires at least one browser (matchbox-wm launches browsers[0] fullscreen)
	if resolvedMode == "kiosk" && len(d.Browsers) == 0 {
		errs = append(errs, ValidationError{
			Path:    "spec.runtime.desktop.browsers",
			Message: "desktop.mode: kiosk requires at least one browser in spec.runtime.desktop.browsers (the first entry is launched fullscreen)",
		})
	}

	// --- Geometry validation ---
	geometryRe := regexp.MustCompile(`^[0-9]+x[0-9]+$`)
	if d.Geometry != "" && !geometryRe.MatchString(d.Geometry) {
		errs = append(errs, ValidationError{
			Path:    "spec.runtime.desktop.geometry",
			Message: fmt.Sprintf("desktop.geometry %q does not match ^[0-9]+x[0-9]+$ (example: 1920x1080; use lowercase x)", d.Geometry),
		})
	}

	// --- AMI / Ubuntu-only guard ---
	ami := p.Spec.Runtime.AMI
	switch {
	case strings.HasPrefix(ami, "ubuntu-"), strings.HasPrefix(ami, "dlami-ubuntu-"):
		// Known Ubuntu slug — OK; KasmVNC ships noble + jammy debs. The DLAMI
		// slug resolves (at km create) to AWS's Ubuntu-based GPU image.
	case rawAMIIDPatternLocal.MatchString(ami):
		// Raw AMI ID — cannot determine OS family offline; emit a WARN so the
		// operator is aware but validation does not block create.
		errs = append(errs, ValidationError{
			Path: "spec.runtime.desktop.enabled",
			Message: fmt.Sprintf(
				"desktop is enabled but spec.runtime.ami %q is a raw AMI ID — km cannot verify the OS family offline. "+
					"KasmVNC v1 supports Ubuntu 24.04/22.04 only; ensure your AMI is Ubuntu-based before km create",
				ami),
			IsWarning: true,
		})
	default:
		// Known non-Ubuntu slug (e.g. "amazon-linux-2023") or empty (platform
		// default is Amazon Linux 2023) — KasmVNC has no RHEL/AL2023 packages.
		amiDesc := ami
		if amiDesc == "" {
			amiDesc = "empty (platform default is Amazon Linux 2023)"
		}
		errs = append(errs, ValidationError{
			Path: "spec.runtime.desktop.enabled",
			Message: fmt.Sprintf(
				"desktop is enabled but spec.runtime.ami %s is not an Ubuntu slug. "+
					"KasmVNC v1 supports Ubuntu 24.04 and 22.04 only (set spec.runtime.ami: ubuntu-24.04 or ubuntu-22.04)",
				amiDesc),
		})
	}

	return errs
}

// validateAdditionalSnapshots enforces Layer 1 (offline, no AWS calls) rules for the
// additionalSnapshots field per SNAP-02. Path convention: spec.runtime.additionalSnapshots[i].<field>.
func validateAdditionalSnapshots(p *SandboxProfile) []ValidationError {
	if len(p.Spec.Runtime.AdditionalSnapshots) == 0 {
		return nil
	}

	var errs []ValidationError

	// EC2-only substrate check (also in service_hcl.go for compile-time defense-in-depth).
	substrate := p.Spec.Runtime.Substrate
	if !strings.HasPrefix(substrate, "ec2") {
		errs = append(errs, ValidationError{
			Path:    "spec.runtime.additionalSnapshots",
			Message: fmt.Sprintf("additionalSnapshots is not supported for %s substrate", substrate),
		})
		// Continue — report all issues at once so the operator can fix them in one pass.
	}

	snapIDRe := regexp.MustCompile(`^snap-[0-9a-f]{8,17}$`)

	// Reserved mount points (top-level exact match only — /opt/foo is fine, /opt is not).
	reserved := map[string]bool{
		"/": true, "/shared": true, "/workspace": true,
		"/proc": true, "/sys": true, "/dev": true,
		"/etc": true, "/usr": true, "/var": true,
		"/root": true, "/home": true, "/boot": true,
		"/tmp": true, "/run": true, "/opt": true,
	}

	seenMountPoints := map[string]int{} // mountPoint → first-seen index
	seenDevices := map[string]int{}     // explicit device → first-seen index

	// Pre-load additionalVolume mountPoint for collision check.
	var addlVolMP string
	if p.Spec.Runtime.AdditionalVolume != nil {
		addlVolMP = p.Spec.Runtime.AdditionalVolume.MountPoint
	}

	for i, snap := range p.Spec.Runtime.AdditionalSnapshots {
		pathBase := fmt.Sprintf("spec.runtime.additionalSnapshots[%d]", i)

		// snapshotId regex: ^snap-[0-9a-f]{8,17}$
		if !snapIDRe.MatchString(snap.SnapshotID) {
			errs = append(errs, ValidationError{
				Path:    pathBase + ".snapshotId",
				Message: fmt.Sprintf("snapshotId %q does not match ^snap-[0-9a-f]{8,17}$", snap.SnapshotID),
			})
		}

		// mountPoint must be an absolute path.
		if !strings.HasPrefix(snap.MountPoint, "/") {
			errs = append(errs, ValidationError{
				Path:    pathBase + ".mountPoint",
				Message: fmt.Sprintf("mountPoint %q must be an absolute path", snap.MountPoint),
			})
		} else if reserved[snap.MountPoint] {
			// Reserved path (exact match only).
			errs = append(errs, ValidationError{
				Path:    pathBase + ".mountPoint",
				Message: fmt.Sprintf("mountPoint %q is reserved", snap.MountPoint),
			})
		}

		// Collision with additionalVolume.mountPoint.
		if addlVolMP != "" && snap.MountPoint == addlVolMP {
			errs = append(errs, ValidationError{
				Path:    pathBase + ".mountPoint",
				Message: fmt.Sprintf("mountPoint %q collides with spec.runtime.additionalVolume.mountPoint", snap.MountPoint),
			})
		}

		// Collision across additionalSnapshots entries.
		if snap.MountPoint != "" {
			if prev, ok := seenMountPoints[snap.MountPoint]; ok {
				errs = append(errs, ValidationError{
					Path:    pathBase + ".mountPoint",
					Message: fmt.Sprintf("mountPoint %q duplicates spec.runtime.additionalSnapshots[%d].mountPoint", snap.MountPoint, prev),
				})
			} else {
				seenMountPoints[snap.MountPoint] = i
			}
		}

		// Explicit device uniqueness (optional field).
		if snap.Device != "" {
			if prev, ok := seenDevices[snap.Device]; ok {
				errs = append(errs, ValidationError{
					Path:    pathBase + ".device",
					Message: fmt.Sprintf("device %q duplicates spec.runtime.additionalSnapshots[%d].device", snap.Device, prev),
				})
			} else {
				seenDevices[snap.Device] = i
			}
		}

		// Size positivity: Layer 1 only checks < 0; Layer 2 enforces size >= snapshot.VolumeSize.
		// Size == 0 is valid and means "inherit snapshot's native size".
		if snap.Size < 0 {
			errs = append(errs, ValidationError{
				Path:    pathBase + ".size",
				Message: fmt.Sprintf("size %d must be >= 1 when specified (0 means inherit snapshot size)", snap.Size),
			})
		}
	}

	return errs
}

// parseDuration parses a duration string supporting s, m, h, d suffixes.
// Standard Go time.ParseDuration handles s, m, h. We extend it to support d (days).
func parseDuration(s string) (time.Duration, error) {
	if dayStr, ok := strings.CutSuffix(s, "d"); ok {
		days, err := time.ParseDuration(dayStr + "h")
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: %w", s, err)
		}
		return days * 24, nil
	}
	return time.ParseDuration(s)
}

// ValidateSopsBundleFile performs offline checks on a SOPS-encrypted YAML bundle:
//   - the file exists and is readable
//   - the file parses as valid YAML
//   - the file contains a top-level "sops:" metadata block
//
// This function does NOT decrypt the bundle — no AWS / KMS access is performed.
// It is called by km validate and km create to layer file-existence and sops: block
// checks on top of the struct-only check in ValidateSemantic.
//
// Phase 89 SOPS-02.
func ValidateSopsBundleFile(bundlePath string) error {
	data, err := os.ReadFile(bundlePath)
	if err != nil {
		return fmt.Errorf("read sops bundle %s: %w", bundlePath, err)
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		return fmt.Errorf("parse sops bundle %s as YAML: %w", bundlePath, err)
	}
	if _, ok := parsed["sops"]; !ok {
		return fmt.Errorf("sops bundle %s missing top-level 'sops:' metadata block (is the file encrypted with sops?)", bundlePath)
	}
	return nil
}

// emailLooksValid is a permissive RFC-5322-ish check used by the
// notifySlackInviteEmails validator (Rule SE2). It does not verify
// deliverability — the Slack API call is the authoritative gate.
var emailRegex = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

func emailLooksValid(s string) bool {
	return emailRegex.MatchString(s)
}

// IsAbstractFragment reports whether the raw YAML bytes represent a profile
// fragment marked as abstract via `metadata.abstract: true`.
//
// Abstract profiles are partial base definitions intended for inheritance only.
// km validate skips standalone validation checks for abstract fragments;
// they are expected to omit required fields that concrete children will supply.
//
// Phase 117 (Plan 01). Any error (YAML parse, missing key, wrong type) returns
// false — no panic, fail-open.
func IsAbstractFragment(raw []byte) bool {
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return false
	}
	meta, ok := doc["metadata"]
	if !ok {
		return false
	}
	metaMap, ok := meta.(map[string]any)
	if !ok {
		return false
	}
	abstract, ok := metaMap["abstract"]
	if !ok {
		return false
	}
	v, ok := abstract.(bool)
	return ok && v
}

// inboundDomainEntry / inboundExactEntry duplicate reDomainEntry / reExactEntry
// in pkg/slack/bridge/default_route.go (bridge.ValidateEmailEntry) and the
// routeDomainEntry / routeExactEntry copies in internal/app/config. pkg/profile
// must not import pkg/slack/bridge, so the three copies are held in lockstep by
// a shared test table (TestValidateInboundEmailEntry_MirrorsBridge ↔
// emailEntryCases ↔ TestValidateRouteEmailEntry_MirrorsBridge): change all three.
var inboundDomainEntry = regexp.MustCompile(`^\*@(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)
var inboundExactEntry = regexp.MustCompile(`^[^@\s*,]+@(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)

// validateInboundEmailEntry accepts an exact address or exactly `*@<domain>`
// (case-insensitive, trimmed). Any other use of `*` is an error so a typo
// cannot widen the allowlist.
func validateInboundEmailEntry(s string) error {
	n := strings.ToLower(strings.TrimSpace(s))
	if inboundDomainEntry.MatchString(n) || inboundExactEntry.MatchString(n) {
		return nil
	}
	return fmt.Errorf("allowlist entry %q: must be an email address or *@<domain>", s)
}
