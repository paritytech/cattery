package providers

import (
	"cattery/lib/config"
	"cattery/lib/trays"
	"context"
	"fmt"
	"os/exec"
	"strings"

	log "github.com/sirupsen/logrus"
)

type DockerProvider struct {
	name   string
	config config.ProviderConfig

	logger *log.Entry
}

func NewDockerProvider(name string, providerConfig config.ProviderConfig) *DockerProvider {
	return &DockerProvider{
		name:   name,
		config: providerConfig,
		logger: log.WithFields(log.Fields{
			"name":         "DockerProvider",
			"providerName": name,
			"providerType": "docker",
		}),
	}
}

func (d *DockerProvider) GetProviderName() string {
	return d.name
}

// StartDeploy launches the container in detached mode. The container name is
// the trayId, which is the only handle CleanTray needs. `docker run -d`
// returns once the container is started, so there is no separate wait phase.
func (d *DockerProvider) StartDeploy(ctx context.Context, tray *trays.Tray) error {
	containerName := tray.Id

	trayConfig, ok := tray.TrayConfig().(config.DockerTrayConfig)
	if !ok {
		return fmt.Errorf("unexpected tray config type for docker provider, tray %s", tray.Id)
	}

	image := trayConfig.Image
	serverUrl := config.Get().Server.AdvertiseUrl

	dockerCommand := exec.CommandContext(ctx, "docker", "run", "-d", "--rm",
		"--add-host=host.docker.internal:host-gateway",
		"--name", containerName,
		image,
		"/action-runner/cattery/cattery", "agent", "-i", tray.Id, "-s", serverUrl, "--token", tray.Token, "--runner-folder", "/action-runner")

	// The command line carries the tray's agent token, so it is not logged.
	d.logger.Infof("Starting docker container %s from image %s", containerName, image)
	err := dockerCommand.Run()

	if err != nil {
		d.logger.Error("Failed to run docker command: ", err)
		return err
	}

	return nil
}

func (d *DockerProvider) WaitDeploy(_ context.Context, _ *trays.Tray) error {
	return nil
}

func (d *DockerProvider) CleanTray(ctx context.Context, tray *trays.Tray) error {
	dockerCommand := exec.CommandContext(ctx, "docker", "container", "stop", tray.Id)
	dockerCommandOutput, err := dockerCommand.CombinedOutput()
	if err != nil {
		output := string(dockerCommandOutput)
		d.logger.Trace(output)

		if strings.Contains(strings.ToLower(output), "no such container") {
			d.logger.Trace("No such container: ", tray.Id)
			return nil
		}
		return err
	}

	return nil
}
