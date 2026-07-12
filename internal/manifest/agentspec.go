package manifest

import (
	agentpb "github.com/tidefly-oss/tidefly-plane/internal/agent/proto"
	"github.com/tidefly-oss/tidefly-plane/internal/models"
)

// proxyNetwork mirrors the constant of the same name in internal/jobs —
// duplicated here rather than imported to avoid manifest depending on jobs
// (jobs already depends on manifest; the reverse would cycle).
const proxyNetwork = "tidefly_proxy"

// ToCmdDeploy converts a ResolvedManifest into an agentpb.CmdDeploy for
// sending to a remote worker — the worker-hosted counterpart of
// ToContainerSpec (which targets the local runtime.Runtime instead). This
// is the single source of truth for the mapping; internal/jobs previously
// had its own near-duplicate (resolvedToDeployCmd) which has been removed
// in favor of this.
//
// hostPort: pass 0 to let the worker's Docker daemon assign a free host
// port dynamically (the normal case — Traefik picks up the assigned port
// from DeployResult/HealResult/ScaleResult after the fact). Pass a
// non-zero value only if a fixed port was explicitly configured.
func ToCmdDeploy(svc *models.Service, r *ResolvedManifest, hostPort int32) *agentpb.CmdDeploy {
	env := make([]string, 0, len(r.Container.Env))
	for _, e := range r.Container.Env {
		env = append(env, e.Name+"="+e.Value)
	}

	volumes := make([]*agentpb.VolumeMount, 0, len(r.Container.Volumes))
	for _, v := range r.Container.Volumes {
		volumes = append(volumes, &agentpb.VolumeMount{
			Source: v.Name,
			Target: v.MountPath,
		})
	}

	var ports []*agentpb.PortSpec
	if r.Expose.Port > 0 {
		ports = append(ports, &agentpb.PortSpec{
			ContainerPort: int32(r.Expose.Port),
			HostPort:      hostPort, // 0 = dynamic, assigned by the worker's Docker daemon
			Protocol:      "tcp",
		})
	}

	limits := resourceLimitsFromSpec(r.Container.Resources)

	return &agentpb.CmdDeploy{
		ProjectId:   svc.ProjectID,
		ServiceName: svc.Name,
		Image:       r.Container.Image,
		Env:         env,
		Ports:       ports,
		Labels: map[string]string{
			"tidefly.service":    svc.Name,
			"tidefly.service-id": svc.ID.String(),
			"tidefly.project":    svc.ProjectID,
		},
		Limits:  limits,
		Volumes: volumes,
		Network: proxyNetwork, // safe: the agent creates it on the worker if missing
	}
}

// resourceLimitsFromSpec is intentionally conservative: unset/unparseable
// values just mean "no limit" rather than erroring the deploy over a
// malformed resource string. A parse failure here shouldn't ever block
// getting a service running.
func resourceLimitsFromSpec(r *ResourceSpec) *agentpb.ResourceLimits {
	if r == nil {
		return nil
	}
	limits := &agentpb.ResourceLimits{}
	if bytes, ok := parseMemoryBytes(r.MemoryLimit); ok {
		limits.MemoryBytes = bytes
	}
	if shares, ok := parseCPUShares(r.CPULimit); ok {
		limits.CpuShares = shares
	}
	return limits
}

// RequestFromResources converts a ResolvedManifest's resource requests
// (not limits — requests are what the scheduler should reserve) into a
// scheduler.ResourceRequest-shaped pair. Returns zero values (meaning "no
// hard requirement") when unset or unparseable.
func RequestFromResources(r *ResourceSpec) (cpuCores, memMB float64) {
	if r == nil {
		return 0, 0
	}
	if cores, ok := parseCPUShares(r.CPU); ok {
		cpuCores = cores
	}
	if bytes, ok := parseMemoryBytes(r.Memory); ok {
		memMB = float64(bytes) / (1024 * 1024)
	}
	return cpuCores, memMB
}
