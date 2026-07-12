package reconciler

import (
	"context"
	"fmt"

	agentpb "github.com/tidefly-oss/tidefly-plane/internal/agent/proto"
	"github.com/tidefly-oss/tidefly-plane/internal/manifest"
	"github.com/tidefly-oss/tidefly-plane/internal/models"
)

// healRemote is the worker-hosted counterpart of heal(): tells the agent to
// remove and recreate the service's container(s) from scratch. Persists the
// (possibly new) AssignedPort so the Traefik provider can route to it.
func (r *Reconciler) healRemote(ctx context.Context, workerID string, svc *models.Service, resolved *manifest.ResolvedManifest) {
	deploy := manifest.ToCmdDeploy(svc, resolved, 0)

	res, err := r.agentClient.SendHeal(ctx, workerID, svc.Name, "reconciler", deploy)
	if err != nil {
		r.log.Error("reconciler", fmt.Sprintf("heal (remote worker=%s) failed for %q", workerID, svc.Name), err)
		r.db.Model(svc).Updates(map[string]any{"status": models.ServiceStatusFailed, colLastError: err.Error()})
		r.notify(ctx, svc.Name, models.SeverityError, fmt.Sprintf("self-heal FAILED for %q on worker %s: %s — manual intervention required", svc.Name, workerID, err.Error()))
		return
	}

	updates := map[string]any{"status": models.ServiceStatusRunning, colLastError: ""}
	if res != nil && res.AssignedPort > 0 {
		updates["assigned_port"] = res.AssignedPort
	}
	r.db.Model(svc).Updates(updates)
	r.log.Info("reconciler", fmt.Sprintf("heal (remote worker=%s): %q recovered", workerID, svc.Name))
	r.notify(ctx, svc.Name, models.SeverityInfo, fmt.Sprintf("service %q recovered automatically on worker %s", svc.Name, workerID))
}

// autoscaleRemote is the worker-hosted counterpart of scaleUp/scaleDown —
// unlike the local runtime path (which creates/removes one container at a
// time), the agent's CmdAutoscale command handles both directions in a
// single round trip, so there's no separate scale-down variant here.
func (r *Reconciler) autoscaleRemote(ctx context.Context, workerID string, svc *models.Service, resolved *manifest.ResolvedManifest, current int) {
	target := resolved.Scaling.Replicas
	if target < 1 {
		target = 1
	}

	deploy := manifest.ToCmdDeploy(svc, resolved, 0)

	r.log.Info("reconciler", fmt.Sprintf("autoscale (remote worker=%s): %s %d→%d", workerID, svc.Name, current, target))

	res, err := r.agentClient.SendAutoscale(ctx, workerID, svc.Name, int32(current), int32(target), deploy)
	if err != nil {
		r.log.Error("reconciler", fmt.Sprintf("autoscale (remote worker=%s) failed for %q", workerID, svc.Name), err)
		return
	}

	// The primary replica's port is what Traefik routes to — additional
	// replicas beyond the first aren't individually exposed (matches the
	// local behavior, where only the base container name is registered as
	// an ingress target; replica containers scale capacity behind it once
	// worker-side load balancing exists, tracked as a later phase).
	if res != nil && len(res.AssignedPorts) > 0 && res.AssignedPorts[0] > 0 {
		r.db.Model(svc).Update("assigned_port", res.AssignedPorts[0])
	}
}

// updateRemote is the worker-hosted counterpart of update() — deploys the
// new image via the strategy configured on the manifest (blue-green or
// rolling; "recreate" falls back to a heal since that's functionally the
// same thing: remove everything, redeploy fresh).
func (r *Reconciler) updateRemote(ctx context.Context, workerID string, svc *models.Service, resolved *manifest.ResolvedManifest) {
	r.log.Info("reconciler", fmt.Sprintf("update (remote worker=%s): %q strategy=%s", workerID, svc.Name, resolved.Scaling.Strategy))
	r.db.Model(svc).Update("status", models.ServiceStatusDeploying)

	deploy := manifest.ToCmdDeploy(svc, resolved, 0)

	var assignedPort int32
	var err error

	switch resolved.Scaling.Strategy {
	case "blue-green":
		var res *agentpb.HealResult
		res, err = r.agentClient.SendBlueGreen(ctx, workerID, svc.Name, svc.ActiveSlot(), resolved.Expose.Domain, int32(resolved.Expose.Port), resolved.Expose.TLS, deploy)
		if res != nil {
			assignedPort = res.AssignedPort
		}
	default:
		var res *agentpb.ScaleResult
		target := int32(resolved.Scaling.Replicas)
		if target < 1 {
			target = 1
		}
		res, err = r.agentClient.SendRollingUpdate(ctx, workerID, svc.Name, target, deploy)
		if res != nil && len(res.AssignedPorts) > 0 {
			assignedPort = res.AssignedPorts[0]
		}
	}

	if err != nil {
		r.log.Error("reconciler", fmt.Sprintf("update (remote worker=%s) failed for %q", workerID, svc.Name), err)
		r.db.Model(svc).Updates(map[string]any{"status": models.ServiceStatusFailed, colLastError: err.Error()})
		return
	}

	updates := map[string]any{
		"status":           models.ServiceStatusRunning,
		"deployed_digest":  svc.RemoteDigest,
		"update_available": false,
		"update_source":    "",
		colLastError:       "",
	}
	if assignedPort > 0 {
		updates["assigned_port"] = assignedPort
	}
	r.db.Model(svc).Updates(updates)
	r.notify(ctx, svc.Name, models.SeverityInfo, fmt.Sprintf("service %q updated to latest image on worker %s", svc.Name, workerID))
}
