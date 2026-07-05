package system

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	dockercontainer "github.com/docker/docker/api/types/container"
	dockerfilters "github.com/docker/docker/api/types/filters"
	dockerimage "github.com/docker/docker/api/types/image"
	dockernetwork "github.com/docker/docker/api/types/network"
	dockerclient "github.com/docker/docker/client"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/eventbus"
)

const (
	systemUpdateID  = "system-update"
	containerHealth = 60 * time.Second
)

type UpdateInput struct{}

type UpdateOutput struct {
	Body struct {
		Message    string   `json:"message"`
		Components []string `json:"components"`
	}
}

var componentImages = map[string]string{
	componentPlane: "tidefly/tidefly-plane",
	componentUI:    "tidefly/tidefly-ui",
}

func containerName(component string) string {
	name := os.Getenv("TIDEFLY_CONTAINER_NAME")
	switch component {
	case componentPlane:
		if name != "" {
			return name
		}
		return "tidefly_backend"
	case componentUI:
		return "tidefly_ui"
	}
	return ""
}

func (h *Handler) updateSelf(ctx context.Context, _ *UpdateInput) (*UpdateOutput, error) {
	info, err := h.fetchVersionInfo(ctx)
	if err != nil {
		return nil, huma.Error503ServiceUnavailable("cannot reach GitHub: " + err.Error())
	}
	if !info.AnyUpdateAvailable {
		out := &UpdateOutput{}
		out.Body.Message = "all components are up to date"
		return out, nil
	}

	var toUpdate []ComponentVersion
	for _, c := range info.Components {
		if c.UpdateAvailable {
			toUpdate = append(toUpdate, c)
		}
	}

	var names []string
	for _, c := range toUpdate {
		names = append(names, c.Name)
	}

	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		if err := h.pullAndRestartAll(bgCtx, toUpdate); err != nil {
			h.log.Errorw("self_update", "update failed", "error", err.Error())
			h.publishFailed(err.Error())
		}
	}()

	out := &UpdateOutput{}
	out.Body.Message = "update initiated — services will restart shortly"
	out.Body.Components = names
	return out, nil
}

func (h *Handler) pullAndRestartAll(ctx context.Context, components []ComponentVersion) error {
	h.log.Info("self_update", fmt.Sprintf("pullAndRestartAll started for %d components", len(components)))

	cli, err := dockerclient.NewClientWithOpts(
		dockerclient.FromEnv,
		dockerclient.WithAPIVersionNegotiation(),
	)
	if err != nil {
		return fmt.Errorf("docker client: %w", err)
	}
	defer func() { _ = cli.Close() }()

	// Pull all images in parallel
	var wg sync.WaitGroup
	for _, c := range components {
		img, ok := componentImages[c.Name]
		if !ok {
			continue
		}
		imageName := img + ":latest"
		wg.Add(1)
		go func(name, image string) {
			defer wg.Done()
			h.publishProgress("pulling", "pulling "+image)
			rc, err := cli.ImagePull(ctx, image, dockerimage.PullOptions{})
			if err != nil {
				h.publishFailed(err.Error())
				return
			}
			defer func() { _ = rc.Close() }()
			dec := json.NewDecoder(rc)
			for dec.More() {
				var msg struct {
					Status string `json:"status"`
				}
				if err := dec.Decode(&msg); err != nil {
					continue
				}
				h.publishProgress("pulling", msg.Status)
			}
			h.publishProgress("pulled", image+" ready")
		}(c.Name, imageName)
	}
	wg.Wait()

	// Blue-green UI then Plane
	for _, name := range []string{componentUI, componentPlane} {
		var comp *ComponentVersion
		for i := range components {
			if components[i].Name == name {
				comp = &components[i]
				break
			}
		}
		if comp == nil {
			continue
		}
		cn := containerName(name)
		if cn == "" {
			continue
		}
		img, ok := componentImages[name]
		if !ok {
			continue
		}
		if err := h.blueGreenUpdate(ctx, cli, cn, img+":latest", name == componentPlane); err != nil {
			h.publishFailed(fmt.Sprintf("failed to update %s: %s", cn, err.Error()))
			continue
		}
		h.publishProgress("restarted", cn+" updated with zero downtime")
	}

	globalVersionCache.set(nil)

	h.bus.Publish(eventbus.Event{
		Type:    eventbus.EventDeployDone,
		Topic:   eventbus.TopicDeploy,
		Payload: eventbus.DeployDonePayload{DeployID: systemUpdateID},
	})
	return nil
}

func (h *Handler) blueGreenUpdate(ctx context.Context, cli *dockerclient.Client, name, newImage string, isSelf bool) error {
	greenName := name + "_green"
	h.publishProgress("restarting", fmt.Sprintf("starting %s (blue-green)", greenName))

	info, err := cli.ContainerInspect(ctx, name)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", name, err)
	}

	originalPortBindings := info.HostConfig.PortBindings
	_ = cli.ContainerRemove(ctx, greenName, dockercontainer.RemoveOptions{Force: true})

	// Inspect the freshly pulled image so we carry over ITS labels (e.g.
	// org.opencontainers.image.version) instead of the old container's
	// stale ones — otherwise the version check keeps reporting the old
	// version forever, since it reads Labels off the live container.
	newImageInfo, _, err := cli.ImageInspectWithRaw(ctx, newImage)
	if err != nil {
		return fmt.Errorf("inspect new image %s: %w", newImage, err)
	}

	containerCfg := info.Config
	containerCfg.Image = newImage
	if newImageInfo.Config != nil && newImageInfo.Config.Labels != nil {
		containerCfg.Labels = newImageInfo.Config.Labels
	}
	hostCfg := info.HostConfig
	hostCfg.PortBindings = nil
	hostCfg.PublishAllPorts = false

	networkCfg := &dockernetwork.NetworkingConfig{
		EndpointsConfig: make(map[string]*dockernetwork.EndpointSettings),
	}
	for netName, endpoint := range info.NetworkSettings.Networks {
		networkCfg.EndpointsConfig[netName] = &dockernetwork.EndpointSettings{Aliases: endpoint.Aliases}
	}

	created, err := cli.ContainerCreate(ctx, containerCfg, hostCfg, networkCfg, nil, greenName)
	if err != nil {
		return fmt.Errorf("create %s: %w", greenName, err)
	}

	for netName, endpoint := range info.NetworkSettings.Networks {
		if netName == hostCfg.NetworkMode.NetworkName() {
			continue
		}
		if err := cli.NetworkConnect(ctx, endpoint.NetworkID, created.ID, &dockernetwork.EndpointSettings{
			Aliases: endpoint.Aliases,
		}); err != nil {
			h.log.Warnw("self_update", "network connect failed", "network", netName, "error", err)
		}
	}

	if err := cli.ContainerStart(ctx, created.ID, dockercontainer.StartOptions{}); err != nil {
		_ = cli.ContainerRemove(ctx, created.ID, dockercontainer.RemoveOptions{Force: true})
		return fmt.Errorf("start %s: %w", greenName, err)
	}

	h.publishProgress("restarting", fmt.Sprintf("waiting for %s to be healthy", greenName))
	if err := h.waitContainerHealthy(ctx, cli, created.ID, containerHealth); err != nil {
		_ = cli.ContainerStop(ctx, created.ID, dockercontainer.StopOptions{})
		_ = cli.ContainerRemove(ctx, created.ID, dockercontainer.RemoveOptions{Force: true})
		return fmt.Errorf("%s unhealthy, rolled back: %w", greenName, err)
	}

	if isSelf {
		// We cannot safely finish this swap from inside our own process:
		// restoring port bindings on the final container requires stopping
		// the currently running container — which kills the process
		// executing this very code before it can do anything else. Hand off
		// the remaining steps (stop old, recreate green under the final
		// name with restored ports, start) to a short-lived companion
		// updater container instead.
		if err := h.spawnSelfUpdateHelper(ctx, cli, name, greenName, newImage, originalPortBindings); err != nil {
			_ = cli.ContainerStop(ctx, created.ID, dockercontainer.StopOptions{})
			_ = cli.ContainerRemove(ctx, created.ID, dockercontainer.RemoveOptions{Force: true})
			return fmt.Errorf("spawn self-update helper: %w", err)
		}
		return nil
	}

	_ = cli.ContainerStop(ctx, name, dockercontainer.StopOptions{Timeout: new(10)})
	_ = cli.ContainerRemove(ctx, name, dockercontainer.RemoveOptions{Force: true})

	if err := cli.ContainerRename(ctx, created.ID, name); err != nil {
		return fmt.Errorf("rename %s → %s: %w", greenName, name, err)
	}

	// Restore port bindings
	if len(originalPortBindings) > 0 {
		h.publishProgress("restarting", fmt.Sprintf("restoring port bindings for %s", name))
		_ = cli.ContainerStop(ctx, name, dockercontainer.StopOptions{Timeout: new(5)})
		_ = cli.ContainerRemove(ctx, name, dockercontainer.RemoveOptions{Force: true})
		containerCfg.Image = newImage
		hostCfg.PortBindings = originalPortBindings
		if restored, err := cli.ContainerCreate(ctx, containerCfg, hostCfg, networkCfg, nil, name); err == nil {
			_ = cli.ContainerStart(ctx, restored.ID, dockercontainer.StartOptions{})
		}
	}

	go func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = cli.ImagesPrune(cleanCtx, dockerfilters.NewArgs(dockerfilters.Arg("dangling", "true")))
	}()

	return nil
}

func (h *Handler) waitContainerHealthy(ctx context.Context, cli *dockerclient.Client, id string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		inspect, err := cli.ContainerInspect(ctx, id)
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		if inspect.State.Health == nil {
			if inspect.State.Running {
				return nil
			}
		} else {
			switch inspect.State.Health.Status {
			case "healthy":
				return nil
			case "unhealthy":
				return fmt.Errorf("container reported unhealthy")
			}
		}
		if !inspect.State.Running {
			return fmt.Errorf("container exited during startup")
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("container not healthy after %s", timeout)
}

func (h *Handler) publishProgress(step, message string) {
	h.log.Info("self_update", fmt.Sprintf("[%s] %s", step, message))
	h.bus.Publish(eventbus.Event{
		Type:  eventbus.EventDeployProgress,
		Topic: eventbus.TopicDeploy,
		Payload: eventbus.DeployProgressPayload{
			DeployID: systemUpdateID,
			Step:     step,
			Message:  message,
		},
	})
}

func (h *Handler) publishFailed(errMsg string) {
	h.bus.Publish(eventbus.Event{
		Type:  eventbus.EventDeployFailed,
		Topic: eventbus.TopicDeploy,
		Payload: eventbus.DeployFailedPayload{
			DeployID: systemUpdateID,
			Error:    errMsg,
		},
	})
}
