package system

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"time"

	dockercontainer "github.com/docker/docker/api/types/container"
	dockermount "github.com/docker/docker/api/types/mount"
	dockernetwork "github.com/docker/docker/api/types/network"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/go-connections/nat"
)

// ── Companion updater container ────────────────────────────────────────────────
//
// Self-updating the Plane container from within its own running process has a
// hard structural limit: once we free the host port bindings by stopping or
// removing our own container, the OS process executing this code dies with it —
// any Go code scheduled to run afterwards (recreating the container with
// restored port bindings, renaming it, starting it) never gets to run.
//
// To get around this we spawn a short-lived "updater" container from the same
// image, mount the Docker socket into it, and hand off the remaining steps to
// that separate process. Because the helper isn't the container being
// replaced, it can safely stop/remove the old (blue) container and finish the
// swap — even if that kills the process that spawned it midway through.

const (
	updaterEnvOldContainer   = "TIDEFLY_UPDATER_OLD_CONTAINER"
	updaterEnvGreenContainer = "TIDEFLY_UPDATER_GREEN_CONTAINER"
	updaterEnvImage          = "TIDEFLY_UPDATER_IMAGE"
	updaterEnvPortBindings   = "TIDEFLY_UPDATER_PORT_BINDINGS_JSON"

	updaterFinishFlag = "--self-update-finish"
)

// spawnSelfUpdateHelper launches the companion updater container that finishes
// replacing the Plane's own container: stopping/removing the old one,
// recreating the healthy green container under the final name with its
// original port bindings restored, and starting it.
func (h *Handler) spawnSelfUpdateHelper(
	ctx context.Context,
	cli *dockerclient.Client,
	oldName, greenName, image string,
	portBindings nat.PortMap,
) error {
	portsJSON, err := json.Marshal(portBindings)
	if err != nil {
		return fmt.Errorf("marshal port bindings: %w", err)
	}

	helperName := oldName + "_updater"
	_ = cli.ContainerRemove(ctx, helperName, dockercontainer.RemoveOptions{Force: true})

	cfg := &dockercontainer.Config{
		Image: image,
		Entrypoint: []string{
			"/app/tidefly-plane",
			updaterFinishFlag,
		},
		Env: []string{
			updaterEnvOldContainer + "=" + oldName,
			updaterEnvGreenContainer + "=" + greenName,
			updaterEnvImage + "=" + image,
			updaterEnvPortBindings + "=" + string(portsJSON),
		},
	}

	hostCfg := &dockercontainer.HostConfig{
		AutoRemove: true,
		Mounts: []dockermount.Mount{
			{
				Type:   dockermount.TypeBind,
				Source: "/var/run/docker.sock",
				Target: "/var/run/docker.sock",
			},
		},
	}

	created, err := cli.ContainerCreate(ctx, cfg, hostCfg, nil, nil, helperName)
	if err != nil {
		return fmt.Errorf("create updater helper: %w", err)
	}

	if err := cli.ContainerStart(ctx, created.ID, dockercontainer.StartOptions{}); err != nil {
		return fmt.Errorf("start updater helper: %w", err)
	}

	h.publishProgress("restarting", "handed off to updater helper — plane will restart shortly")
	return nil
}

// ── Finish step — runs inside the helper container ────────────────────────────

// RunSelfUpdateFinish is invoked via the `--self-update-finish` CLI flag.
// It reads its instructions from env vars (set by spawnSelfUpdateHelper),
// stops/removes the old (blue) container, recreates the already-verified
// green container under the final name with its original port bindings
// restored, starts it, and exits. Docker's AutoRemove cleans up this helper
// container once the process exits.
func RunSelfUpdateFinish() {
	oldName := mustGetenv(updaterEnvOldContainer)
	greenName := mustGetenv(updaterEnvGreenContainer)
	image := mustGetenv(updaterEnvImage)
	portsJSON := mustGetenv(updaterEnvPortBindings)

	var portBindings nat.PortMap
	if err := json.Unmarshal([]byte(portsJSON), &portBindings); err != nil {
		slog.Error("self_update_finish: decode port bindings failed", "error", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cli, err := dockerclient.NewClientWithOpts(
		dockerclient.FromEnv,
		dockerclient.WithAPIVersionNegotiation(),
	)
	if err != nil {
		slog.Error("self_update_finish: docker client", "error", err)
		return
	}
	defer func() { _ = cli.Close() }()

	// Inspect green BEFORE touching the old container — we need its config
	// (labels, env, mounts, networks) to recreate it under the final name.
	greenInfo, err := cli.ContainerInspect(ctx, greenName)
	if err != nil {
		slog.Error("self_update_finish: inspect green failed", "error", err)
		return
	}

	// Old container is safe to kill from here — this process isn't running
	// inside it.
	slog.Info("self_update_finish: stopping old container", "name", oldName)
	_ = cli.ContainerStop(ctx, oldName, dockercontainer.StopOptions{Timeout: new(10)})
	_ = cli.ContainerRemove(ctx, oldName, dockercontainer.RemoveOptions{Force: true})

	_ = cli.ContainerStop(ctx, greenName, dockercontainer.StopOptions{Timeout: new(10)})
	_ = cli.ContainerRemove(ctx, greenName, dockercontainer.RemoveOptions{Force: true})

	containerCfg := greenInfo.Config
	containerCfg.Image = image
	if newImageInfo, _, err := cli.ImageInspectWithRaw(ctx, image); err == nil {
		if newImageInfo.Config != nil && newImageInfo.Config.Labels != nil {
			containerCfg.Labels = newImageInfo.Config.Labels
		}
	} else {
		slog.Warn("self_update_finish: could not inspect new image for fresh labels", "error", err)
	}
	hostCfg := greenInfo.HostConfig
	hostCfg.PortBindings = portBindings
	hostCfg.PublishAllPorts = false

	networkCfg := &dockernetwork.NetworkingConfig{
		EndpointsConfig: make(map[string]*dockernetwork.EndpointSettings),
	}
	for netName, endpoint := range greenInfo.NetworkSettings.Networks {
		networkCfg.EndpointsConfig[netName] = &dockernetwork.EndpointSettings{Aliases: endpoint.Aliases}
	}

	slog.Info("self_update_finish: recreating with restored ports", "name", oldName)
	final, err := cli.ContainerCreate(ctx, containerCfg, hostCfg, networkCfg, nil, oldName)
	if err != nil {
		slog.Error("self_update_finish: recreate failed", "error", err)
		return
	}

	if err := cli.ContainerStart(ctx, final.ID, dockercontainer.StartOptions{}); err != nil {
		slog.Error("self_update_finish: start failed", "error", err)
		return
	}

	slog.Info("self_update_finish: done, plane restored with original ports", "name", oldName)
}

func mustGetenv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		slog.Error("self_update_finish: missing required env var", "key", key)
	}
	return v
}
