package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	"github.com/kcrow-io/plugins/pkg/cgroup"
	"github.com/kcrow-io/plugins/pkg/log"
	"github.com/kcrow-io/plugins/pkg/plugins"
	"github.com/opencontainers/cgroups"
)

const PluginName = "memory"

type Config struct {
	Disabled          bool     `json:"disabled,omitempty"`
	IncludeNamespaces []string `json:"include-namespace,omitempty"`
	ExcludeNamespaces []string `json:"exclude-namespace,omitempty"`
	HighRatio         float64  `json:"high-ratio,omitempty"`
	LogPath           string   `json:"log_path,omitempty"`
}

type Plugin struct {
	config                Config
	kubepodsMemoryHighSet atomic.Bool
}

func New() *Plugin {
	return &Plugin{config: Config{HighRatio: 0.8}}
}

func (p *Plugin) Name() string { return PluginName }

func (p *Plugin) Configure(ctx context.Context, config, _, _ string) (stub.EventMask, error) {
	logger := log.G(ctx).WithField(plugins.FieldName, PluginName)
	if config != "" {
		var cfg Config
		if err := json.Unmarshal([]byte(config), &cfg); err != nil {
			return 0, fmt.Errorf("failed to parse config parameter: %w", err)
		}
		p.config.Disabled = cfg.Disabled
		if len(cfg.IncludeNamespaces) > 0 {
			p.config.IncludeNamespaces = cfg.IncludeNamespaces
		}
		if len(cfg.ExcludeNamespaces) > 0 {
			p.config.ExcludeNamespaces = cfg.ExcludeNamespaces
		}
		if cfg.HighRatio > 0 {
			p.config.HighRatio = cfg.HighRatio
		}
		if cfg.LogPath != "" {
			p.config.LogPath = cfg.LogPath
			if err := log.SetupFileLogging(cfg.LogPath); err != nil {
				logger.WithError(err).Warnf("Failed to setup file logging to %s", cfg.LogPath)
			}
		}
	}
	log.PrintBuildInfo(ctx)
	var mask api.EventMask
	mask.Set(api.Event_START_CONTAINER)
	if p.config.Disabled {
		logger.Info("Memory plugin disabled")
		return mask, nil
	}
	if p.config.HighRatio <= 0 || p.config.HighRatio > 1 {
		return 0, fmt.Errorf("invalid high percentage: %f (must be between 0 and 1)", p.config.HighRatio)
	}
	logger.WithField("config", p.config).Info("Memory plugin configured")
	return mask, nil
}

func (p *Plugin) shouldProcessNamespace(namespace string) bool {
	if len(p.config.IncludeNamespaces) > 0 {
		return slices.Contains(p.config.IncludeNamespaces, namespace)
	}
	return !slices.Contains(p.config.ExcludeNamespaces, namespace)
}

// Synchronize initializes only the shared limit, without changing live containers.
func (p *Plugin) Synchronize(ctx context.Context, pods []*api.PodSandbox, containers []*api.Container) ([]*api.ContainerUpdate, error) {
	if !p.config.Disabled && !p.kubepodsMemoryHighSet.Load() {
		p.ensureKubepodsMemoryHigh(ctx, p.syncRoot(pods, containers))
	}
	return nil, nil
}

func (p *Plugin) syncRoot(pods []*api.PodSandbox, containers []*api.Container) string {
	eligible := make(map[string]bool, len(pods))
	for _, pod := range pods {
		if pod.GetId() != "" && p.shouldProcessNamespace(pod.GetNamespace()) {
			eligible[pod.GetId()] = true
		}
	}
	for _, ctr := range containers {
		if !eligible[ctr.GetPodSandboxId()] {
			continue
		}
		if root := kubepodsRoot(ctr); root != "" {
			return root
		}
	}
	return ""
}

func kubepodsRoot(ctr *api.Container) string {
	path := cgroup.NormalizeCgroupPath(ctr.GetLinux().GetCgroupsPath())
	root, _, _ := strings.Cut(path, "/")
	if root == "kubepods.slice" || root == "kubepods" {
		return root
	}
	return ""
}

func memoryFiles() (limit, high string) {
	if cgroups.IsCgroup2UnifiedMode() {
		return "memory.max", "memory.high"
	}
	return "memory.limit_in_bytes", "memory.soft_limit_in_bytes"
}

func (p *Plugin) StartContainer(ctx context.Context, pod *api.PodSandbox, ctr *api.Container) error {
	if p.config.Disabled || !p.shouldProcessNamespace(pod.GetNamespace()) {
		return nil
	}
	if !p.kubepodsMemoryHighSet.Load() {
		p.ensureKubepodsMemoryHigh(ctx, kubepodsRoot(ctr))
	}

	linux := ctr.GetLinux()
	limit := linux.GetResources().GetMemory().GetLimit().GetValue()
	if limit <= 0 {
		return nil
	}
	logger := log.G(ctx).WithField(plugins.FieldName, PluginName).
		WithField("container_name", ctr.GetName()).WithField("pod_namespace", pod.GetNamespace())
	if linux.GetCgroupsPath() == "" {
		logger.Warn("Container has no cgroup path")
		return nil
	}
	_, file := memoryFiles()
	high := int64(float64(limit) * p.config.HighRatio)
	if err := cgroup.WriteCgroupFile(linux.GetCgroupsPath(), "memory", file, strconv.FormatInt(high, 10)); err != nil {
		logger.WithError(err).Warnf("Failed to set %s", file)
	} else {
		logger.WithField(file, high).Infof("Successfully set %s", file)
	}
	return nil
}

func (p *Plugin) kubepodsHigh(limit int64) int64 {
	const maxReduction = 200 << 20 // 200 MiB
	return max(int64(float64(limit)*p.config.HighRatio), limit-maxReduction)
}

func (p *Plugin) ensureKubepodsMemoryHigh(ctx context.Context, root string) {
	if root == "" {
		return
	}
	logger := log.G(ctx).WithField(plugins.FieldName, PluginName).WithField("kubepods_path", root)
	limitFile, highFile := memoryFiles()
	value, err := cgroup.ReadCgroupFile(root, "memory", limitFile)
	if err != nil {
		logger.WithError(err).Warnf("Failed to read kubepods %s", limitFile)
		return
	}
	value = strings.TrimSpace(value)
	if value == "max" {
		logger.Infof("kubepods %s is unlimited, will retry on container start", limitFile)
		return
	}
	limit, err := strconv.ParseInt(value, 10, 64)
	if err != nil || limit < 0 {
		logger.Warnf("Invalid kubepods %s: %q", limitFile, value)
		return
	}
	high := p.kubepodsHigh(limit)
	if err := cgroup.WriteCgroupFile(root, "memory", highFile, strconv.FormatInt(high, 10)); err != nil {
		logger.WithError(err).Warnf("Failed to set kubepods %s", highFile)
		return
	}
	p.kubepodsMemoryHighSet.Store(true)
	logger.WithField(highFile, high).Infof("Successfully set kubepods %s", highFile)
}
