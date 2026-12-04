package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/creova-gif/smallcloud/pkg/core"
)

type ContainerSpec struct {
	OrgID         string `json:"org_id"`
	AppName       string `json:"app_name"`
	ReleaseID     string `json:"release_id"`
	AppDir        string `json:"app_dir"`
	Port          int    `json:"port"`
	CPUMillicores int    `json:"cpu_millicores"`
	MemoryMB      int    `json:"memory_mb"`
	SQLitePath    string `json:"sqlite_path"`
	// SQLiteHostPath is the host-side counterpart of SQLitePath (the
	// container path). When set, its parent dir is bind-mounted at the
	// container's SQLitePath parent — the app keeps its configured path
	// while bytes land somewhere the host can share (e.g. /data is not a
	// real host path on Docker Desktop).
	SQLiteHostPath string `json:"sqlite_host_path,omitempty"`
	// SQLiteReadOnly bind-mounts the sqlite dir read-only — used by edge
	// read replicas (SC_READ_REPLICA=1) so the restored copy can't be
	// written through the mount.
	SQLiteReadOnly bool              `json:"sqlite_read_only,omitempty"`
	Healthcheck    string            `json:"healthcheck"`
	Env            map[string]string `json:"env,omitempty"`
}

type ContainerRuntime interface {
	Start(ctx context.Context, spec ContainerSpec) (upstream string, err error)
	Stop(ctx context.Context, orgID, appName, releaseID string) error
	// Running reports whether the release's container is alive; used by boot
	// reconcile and unhalt restart (containers are --rm with no restart
	// policy, so daemon/host restarts leave dead routes otherwise).
	Running(ctx context.Context, orgID, appName, releaseID string) (bool, error)
	Logs(ctx context.Context, orgID, appName, releaseID string, tail int) (string, error)
}

type NoopRuntime struct{}

func (NoopRuntime) Start(ctx context.Context, spec ContainerSpec) (string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	if err := validateTenantSlugs(spec.OrgID, spec.AppName); err != nil {
		return "", err
	}
	if spec.Port < 1 || spec.Port > 65535 {
		return "", fmt.Errorf("port must be between 1 and 65535, got %d", spec.Port)
	}
	return fmt.Sprintf("127.0.0.1:%d", spec.Port), nil
}

func (NoopRuntime) Stop(ctx context.Context, orgID, appName, releaseID string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return err
	}
	return nil
}

func (NoopRuntime) Running(ctx context.Context, orgID, appName, releaseID string) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return false, err
	}
	return true, nil
}

func (NoopRuntime) Logs(ctx context.Context, orgID, appName, releaseID string, tail int) (string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return "", err
	}
	if err := validateReleaseID(releaseID); err != nil {
		return "", err
	}
	return "", nil
}

type DockerRuntime struct {
	Binary              string
	CommandRunner       func(ctx context.Context, name string, args ...string) ([]byte, error)
	HealthProbeTimeout  time.Duration
	HealthProbeInterval time.Duration
}

func (r DockerRuntime) binaryName() string {
	if strings.TrimSpace(r.Binary) != "" {
		return r.Binary
	}
	return "docker"
}

func (r DockerRuntime) runCmd(ctx context.Context, args ...string) ([]byte, error) {
	if r.CommandRunner != nil {
		return r.CommandRunner(ctx, r.binaryName(), args...)
	}
	return exec.CommandContext(ctx, r.binaryName(), args...).CombinedOutput()
}

func validateReleaseID(releaseID string) error {
	if strings.TrimSpace(releaseID) == "" {
		return errors.New("release_id is required")
	}
	if strings.ContainsAny(releaseID, " \t\r\n/") {
		return errors.New("release_id contains invalid characters")
	}
	return nil
}

func containerName(orgID, appName, releaseID string) string {
	return fmt.Sprintf("sc-%s-%s-%s", orgID, appName, releaseID)
}

func imageTag(orgID, appName, releaseID string) string {
	return fmt.Sprintf("smallcloud-%s-%s:%s", orgID, appName, releaseID)
}

func (r DockerRuntime) Start(ctx context.Context, spec ContainerSpec) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateTenantSlugs(spec.OrgID, spec.AppName); err != nil {
		return "", err
	}
	if err := validateReleaseID(spec.ReleaseID); err != nil {
		return "", err
	}
	if strings.TrimSpace(spec.AppDir) == "" {
		return "", errors.New("app_dir is required")
	}
	if spec.Port < 1 || spec.Port > 65535 {
		return "", fmt.Errorf("port must be between 1 and 65535, got %d", spec.Port)
	}
	if spec.CPUMillicores < 100 {
		return "", fmt.Errorf("cpuMillicores must be >= 100, got %d", spec.CPUMillicores)
	}
	if spec.MemoryMB < 64 {
		return "", fmt.Errorf("memoryMB must be >= 64, got %d", spec.MemoryMB)
	}

	tag := imageTag(spec.OrgID, spec.AppName, spec.ReleaseID)
	out, err := r.runCmd(ctx, "build", "-t", tag, spec.AppDir)
	if err != nil {
		return "", fmt.Errorf("docker build %q: %w: %s", tag, err, strings.TrimSpace(string(out)))
	}

	name := containerName(spec.OrgID, spec.AppName, spec.ReleaseID)
	portMap := fmt.Sprintf("127.0.0.1:%d:%d", spec.Port, spec.Port)

	runArgs := []string{
		"run", "-d", "--rm",
		"--security-opt", "no-new-privileges:true",
		"--cap-drop", "ALL",
		"--pids-limit", "256",
		"--name", name,
		"--label", "smallcloud.managed=true",
		"--label", "smallcloud.org=" + spec.OrgID,
		"--label", "smallcloud.app=" + spec.AppName,
		"--label", "smallcloud.release=" + spec.ReleaseID,
	}

	if spec.CPUMillicores > 0 {
		runArgs = append(runArgs, "--cpus", fmt.Sprintf("%.3f", float64(spec.CPUMillicores)/1000.0))
	}
	if spec.MemoryMB > 0 {
		runArgs = append(runArgs, "--memory", fmt.Sprintf("%dm", spec.MemoryMB))
	}

	runArgs = append(runArgs, "-p", portMap)

	if sqlitePath := strings.TrimSpace(spec.SQLitePath); sqlitePath != "" {
		sqliteDir := filepath.Dir(sqlitePath)
		hostDir := sqliteDir
		if hostPath := strings.TrimSpace(spec.SQLiteHostPath); hostPath != "" {
			hostDir = filepath.Dir(hostPath)
			if err := os.MkdirAll(hostDir, 0o755); err != nil {
				return "", fmt.Errorf("prepare sqlite host dir %q: %w", hostDir, err)
			}
			// The container runs as its image uid, not the daemon's — a
			// 0755 dir owned by the daemon user is unwritable inside, so
			// every sqlite_path deploy fails at first write. The dir
			// holds only this tenant's db files; world-writable is the
			// standard pattern for container bind mounts.
			if err := os.Chmod(hostDir, 0o777); err != nil {
				return "", fmt.Errorf("chmod sqlite host dir %q: %w", hostDir, err)
			}
		}
		mount := fmt.Sprintf("%s:%s", hostDir, sqliteDir)
		if spec.SQLiteReadOnly {
			mount += ":ro"
		}
		runArgs = append(runArgs, "-v", mount)
		runArgs = append(runArgs, "-e", "SMALLCLOUD_SQLITE_PATH="+sqlitePath)
	}

	// PORT is authoritative (spec's host:container mapping) — injected
	// unless the user's env claims it explicitly.
	if _, ok := spec.Env["PORT"]; !ok {
		runArgs = append(runArgs, "-e", fmt.Sprintf("PORT=%d", spec.Port))
	}

	if len(spec.Env) > 0 {
		keys := make([]string, 0, len(spec.Env))
		for k := range spec.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			runArgs = append(runArgs, "-e", k+"="+spec.Env[k])
		}
	}

	runArgs = append(runArgs, tag)

	out, err = r.runCmd(ctx, runArgs...)
	if err != nil {
		return "", fmt.Errorf("docker run %q: %w: %s", name, err, strings.TrimSpace(string(out)))
	}

	upstream := fmt.Sprintf("127.0.0.1:%d", spec.Port)
	if r.HealthProbeTimeout > 0 {
		healthPath := strings.TrimSpace(spec.Healthcheck)
		if healthPath == "" {
			healthPath = "/healthz"
		}
		if err := core.ProbeHTTPReady(ctx, "http://"+upstream, healthPath, r.HealthProbeInterval, r.HealthProbeTimeout); err != nil {
			_ = r.Stop(context.WithoutCancel(ctx), spec.OrgID, spec.AppName, spec.ReleaseID)
			return "", err
		}
	}

	return upstream, nil
}

// Running reports whether the release container exists and is running.
// A missing container reports false, not an error — callers restart it.
func (r DockerRuntime) Running(ctx context.Context, orgID, appName, releaseID string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return false, err
	}
	if err := validateReleaseID(releaseID); err != nil {
		return false, err
	}
	name := containerName(orgID, appName, releaseID)
	out, err := r.runCmd(ctx, "inspect", "-f", "{{.State.Running}}", name)
	if err != nil {
		// inspect fails when the container doesn't exist; that's "not
		// running", not a reconcile failure.
		return false, nil
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

func (r DockerRuntime) Stop(ctx context.Context, orgID, appName, releaseID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return err
	}
	if err := validateReleaseID(releaseID); err != nil {
		return err
	}

	name := containerName(orgID, appName, releaseID)
	out, err := r.runCmd(ctx, "rm", "-f", name)
	if err != nil {
		return fmt.Errorf("docker rm %q: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (r DockerRuntime) Logs(ctx context.Context, orgID, appName, releaseID string, tail int) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return "", err
	}
	if err := validateReleaseID(releaseID); err != nil {
		return "", err
	}
	if tail <= 0 {
		tail = 100
	}

	name := containerName(orgID, appName, releaseID)
	out, err := r.runCmd(ctx, "logs", "--tail", strconv.Itoa(tail), name)
	if err != nil {
		return "", fmt.Errorf("docker logs %q: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
