package patch

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

var bootIDPattern = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

type receipt struct {
	Exit           *int              `json:"exit_code"`
	Before         map[string]string `json:"before"`
	After          map[string]string `json:"after"`
	RebootRequired bool              `json:"reboot_required"`
	BootID         string            `json:"boot_id"`
}
type verification struct {
	Before      map[string]string `json:"before,omitempty"`
	After       map[string]string `json:"after,omitempty"`
	Inventory   map[string]string `json:"inventory,omitempty"`
	BootChanged bool              `json:"boot_changed,omitempty"`
	ObservedAt  *time.Time        `json:"observed_at,omitempty"`
}

func fail(t *model.PatchPlanTarget, now time.Time, message string) {
	t.Stage = model.PatchStageFailed
	t.Message = truncate(message, 500)
	t.FinishedAt = &now
	if t.RebootOpsTaskID != 0 {
		t.RebootStatus = "failed"
	}
}
func observe(tx *gorm.DB, p *model.PatchPlan, t *model.PatchPlanTarget, now time.Time) error {
	reboot := t.RebootOpsTaskID != 0
	taskID := t.OpsTaskID
	if reboot {
		taskID = t.RebootOpsTaskID
	}
	if taskID == 0 {
		return errors.New("patch target has no task binding")
	}
	var ot model.OpsTaskTarget
	if err := tx.Where("agent_id=? AND task_id=? AND bound_resource=?", t.AgentID, taskID, t.ResourceID).First(&ot).Error; err != nil {
		return err
	}
	switch ot.Status {
	case model.OpsTargetFailed, model.OpsTargetDenied, model.OpsTargetTimeout:
		fail(t, now, ot.Status+": "+ot.Message)
		return nil
	case model.OpsTargetCanceled:
		t.Stage = model.PatchStageCanceled
		t.Message = "canceled before delivery"
		t.FinishedAt = &now
		if reboot {
			t.RebootStatus = "canceled"
		}
		return nil
	case model.OpsTargetUnknown:
		t.Stage = model.PatchStageUnknown
		t.Message = "agent receipt unknown; automatic retry disabled"
		if reboot {
			t.RebootStatus = "unknown"
		}
		return nil
	case model.OpsTargetSuccess:
	default:
		return nil
	}
	var r receipt
	if json.Unmarshal([]byte(ot.ResultJSON), &r) != nil || r.Exit == nil || *r.Exit != 0 || ot.LeasedAt == nil || ot.FinishedAt == nil {
		fail(t, now, "invalid completion receipt")
		return nil
	}
	var pins []missingPatch
	if err := json.Unmarshal([]byte(t.PackagesJSON), &pins); err != nil || len(pins) == 0 {
		return errors.New("missing patch pins")
	}
	var agent model.Agent
	if err := tx.First(&agent, t.AgentID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if agent.ProjectID != p.ProjectID || agent.AgentUUID != t.ResourceID || agent.OSFamily != t.Family || agent.Arch != t.Arch || agent.Status != model.AgentStatusAllowed || !agent.AgentInstalled {
		t.Stage = model.PatchStageUnknown
		t.Message = "agent identity or authorization changed"
		return nil
	}
	proof := verification{}
	var names []string
	for _, m := range pins {
		names = append(names, m.Package)
	}
	if reboot {
		_ = json.Unmarshal([]byte(t.ResultJSON), &proof)
		if !bootIDPattern.MatchString(r.BootID) {
			fail(t, now, "missing pre-reboot boot identity")
			return nil
		}
	} else {
		proof.Before = map[string]string{}
		proof.After = map[string]string{}
		for _, m := range pins {
			before, after := r.Before[m.Package], r.After[m.Package]
			if before != m.Installed || !versionPattern.MatchString(after) {
				fail(t, now, "missing or inconsistent before/after evidence for "+m.Package)
				return nil
			}
			if compare(t.Family, after, m.Fixed) < 0 {
				fail(t, now, fmt.Sprintf("installed %s version %s is below required %s", m.Package, after, m.Fixed))
				return nil
			}
			if after != m.Fixed {
				fail(t, now, "unapproved release for "+m.Package)
				return nil
			}
			proof.Before[m.Package] = before
			proof.After[m.Package] = after
		}
		raw, _ := json.Marshal(proof)
		t.ResultJSON = string(raw)
	}
	t.Stage = model.PatchStageVerifying
	t.Message = "waiting for a new inventory from the agent"
	if now.Sub(*ot.FinishedAt) > time.Hour {
		t.Stage = model.PatchStageUnknown
		t.Message = "verification timed out; awaiting fresh evidence"
	}
	if reboot {
		t.RebootStatus = "requested"
		var boot model.InstanceSystemArg
		err := tx.Where("agent_id=? AND name=? AND collected_at>?", t.AgentID, "kernel.random.boot_id", *ot.FinishedAt).Order("id DESC").First(&boot).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if !bootIDPattern.MatchString(boot.Value) || boot.Value == r.BootID || agent.LastSeenAt.Before(*ot.FinishedAt) {
			t.Message = "waiting for a new boot identity and heartbeat"
			return nil
		}
		proof.BootChanged = true
	}
	// CollectedAt is assigned by Manage when saving a complete inventory, never
	// taken from the clock of the managed host.
	var pkgs []*model.InstancePackage
	if err := tx.Where("agent_id=? AND name IN ? AND collected_at>?", t.AgentID, names, *ot.FinishedAt).Find(&pkgs).Error; err != nil {
		return err
	}
	proof.Inventory = map[string]string{}
	for _, pkg := range pkgs {
		if _, ok := proof.Inventory[pkg.Name]; ok {
			fail(t, now, "ambiguous inventory: "+pkg.Name)
			return nil
		}
		proof.Inventory[pkg.Name] = packageVersion(pkg)
		proof.ObservedAt = &pkg.CollectedAt
	}
	if len(proof.Inventory) != len(pins) {
		return nil
	}
	raw, _ := json.Marshal(proof)
	t.ResultJSON = string(raw)
	for _, m := range pins {
		v := proof.Inventory[m.Package]
		if !versionPattern.MatchString(v) || compare(t.Family, v, m.Fixed) < 0 {
			fail(t, now, fmt.Sprintf("inventory version %s of %s is below required %s", v, m.Package, m.Fixed))
			return nil
		}
	}
	t.VerificationID = "patch-verify-" + sha256Hex(fmt.Sprintf("%d|%d|%s", p.ID, t.ID, raw))[:24]
	t.VerifiedAt = &now
	t.Message = "versions confirmed in fresh package inventory"
	if reboot {
		t.RebootStatus = "done"
		t.RebootedAt = &now
	} else {
		t.InstalledAt = ot.FinishedAt
		t.NeedsReboot = r.RebootRequired
		for _, m := range pins {
			t.NeedsReboot = t.NeedsReboot || m.Reboot
		}
		if t.NeedsReboot {
			t.Stage = model.PatchStageRebootPending
			t.Message = "verified; separate reboot approval required"
			return nil
		}
	}
	t.Stage = model.PatchStageDone
	t.FinishedAt = &now
	return nil
}
