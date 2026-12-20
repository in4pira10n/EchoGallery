package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const (
	MainBinaryBaseName    = "EchoGallery"
	UpdaterBinaryBaseName = "EchoGalleryUpdater"
	RestartDelayEnv       = "ECHOGALLERY_RESTART_DELAY_MS"
)

type LocalUpdateConfig struct {
	Distribute        []string `toml:"distribute" json:"distribute"`
	Include           []string `toml:"include" json:"include"`
	Exclude           []string `toml:"exclude" json:"exclude"`
	UpdatePackageDir  string   `toml:"update_package_dir" json:"update_package_dir"`
	UpdatePackagePath string   `toml:"update_package_path" json:"update_package_path"`
}

type TargetStatus struct {
	SourcePath         string `json:"source_path,omitempty"`
	Manual             bool   `json:"manual"`
	Error              string `json:"error,omitempty"`
	CurrentVersion     string `json:"current_version,omitempty"`
	CurrentVersionCode string `json:"current_version_code,omitempty"`
	CurrentUpdaterHash string `json:"current_updater_hash,omitempty"`
	Path               string `json:"path"`
	Exists             bool   `json:"exists"`
	NeedsUpdate        bool   `json:"needs_update"`
	CurrentHash        string `json:"current_hash,omitempty"`
	PackageHash        string `json:"package_hash,omitempty"`
	CurrentBinary      string `json:"current_binary,omitempty"`
	CurrentUpdater     string `json:"current_updater,omitempty"`
	PackageBinaryName  string `json:"package_binary_name,omitempty"`
	PackageUpdater     string `json:"package_updater,omitempty"`
}

type CheckResult struct {
	CheckID            string         `json:"check_id"`
	PackageVersion     string         `json:"package_version,omitempty"`
	PackageVersionCode string         `json:"package_version_code,omitempty"`
	PackageUpdaterHash string         `json:"package_updater_hash,omitempty"`
	Warnings           []string       `json:"warnings,omitempty"`
	HasUpdate          bool           `json:"has_update"`
	Blocked            bool           `json:"blocked"`
	Compared           int            `json:"compared"`
	Updatable          int            `json:"updatable"`
	PackagePath        string         `json:"package_path,omitempty"`
	PackageBinaryName  string         `json:"package_binary_name,omitempty"`
	PackageUpdaterName string         `json:"package_updater_name,omitempty"`
	PackageHash        string         `json:"package_hash,omitempty"`
	SkippedMissing     int            `json:"skipped_missing"`
	Targets            []TargetStatus `json:"targets"`
	Message            string         `json:"message,omitempty"`
}

type ApplyResult struct {
	Updated    int            `json:"updated"`
	Skipped    int            `json:"skipped"`
	Targets    []TargetStatus `json:"targets"`
	Message    string         `json:"message,omitempty"`
	HasUpdate  bool           `json:"has_update"`
	Restarting bool           `json:"restarting"`
}

type StartOptions struct {
	ExpectedCheckID   string
	SelectedTargets   []string
	CurrentPID        int
	CurrentExecutable string
	RestartArgs       []string
	WorkingDir        string
	Environment       []string
}

type ApplyPlan struct {
	WaitPID           int             `json:"wait_pid"`
	RestartSignalPath string          `json:"restart_signal_path,omitempty"`
	RestartExecutable string          `json:"restart_executable"`
	RestartArgs       []string        `json:"restart_args,omitempty"`
	RestartWorkingDir string          `json:"restart_working_dir,omitempty"`
	RestartEnv        []string        `json:"restart_env,omitempty"`
	MainSourcePath    string          `json:"main_source_path"`
	UpdaterSourcePath string          `json:"updater_source_path"`
	Targets           []ReplaceTarget `json:"targets"`
}

type ReplaceTarget struct {
	ExpectedHash        string `json:"expected_hash,omitempty"`
	ExpectedUpdaterHash string `json:"expected_updater_hash,omitempty"`
	RequestedPath       string `json:"requested_path"`
	MainDest            string `json:"main_dest"`
	UpdaterDest         string `json:"updater_dest"`
}

type preparedPackage struct {
	Root            string
	MainPath        string
	UpdaterPath     string
	MainBinaryName  string
	UpdaterBinName  string
	Version         string
	VersionCode     string
	UpdaterHash     string
	MainHash        string
	PersistentStage bool
}

func DefaultLocalUpdateConfigText() string {
	cfg := LocalUpdateConfig{
		Distribute: []string{
			"/path/to/EchoGallery_1",
			"/path/to/EchoGallery_2",
		},
		UpdatePackageDir: "/path/to/updates",
	}
	data, _ := toml.Marshal(cfg)
	return strings.TrimSpace(string(data)) + "\n"
}

func LoadOrCreateLocalUpdateConfig(path string) (LocalUpdateConfig, string, error) {
	if strings.TrimSpace(path) == "" {
		return LocalUpdateConfig{}, "", errors.New("local update path is empty")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return LocalUpdateConfig{}, "", err
		}
		text := DefaultLocalUpdateConfigText()
		if writeErr := os.WriteFile(path, []byte(text), 0644); writeErr != nil {
			return LocalUpdateConfig{}, "", writeErr
		}
		cfg, parseErr := ParseLocalUpdateConfig(text)
		return cfg, text, parseErr
	}
	text := string(data)
	cfg, err := ParseLocalUpdateConfig(text)
	return cfg, text, err
}

func SaveLocalUpdateConfig(path string, text string) (LocalUpdateConfig, string, error) {
	cfg, err := ParseLocalUpdateConfig(text)
	if err != nil {
		return LocalUpdateConfig{}, "", err
	}
	normalized := NormalizeLocalUpdateConfigText(cfg)
	if err := os.WriteFile(path, []byte(normalized), 0644); err != nil {
		return LocalUpdateConfig{}, "", err
	}
	return cfg, normalized, nil
}

func ParseLocalUpdateConfig(text string) (LocalUpdateConfig, error) {
	var cfg LocalUpdateConfig
	if err := toml.Unmarshal([]byte(text), &cfg); err != nil {
		return LocalUpdateConfig{}, err
	}
	cfg.Distribute = normalizePaths(cfg.Distribute)
	cfg.Include = normalizePaths(cfg.Include)
	cfg.Exclude = normalizePaths(cfg.Exclude)
	cfg.UpdatePackageDir = strings.TrimSpace(cfg.UpdatePackageDir)
	cfg.UpdatePackagePath = strings.TrimSpace(cfg.UpdatePackagePath)
	if cfg.UpdatePackageDir != "" && cfg.UpdatePackagePath != "" {
		return LocalUpdateConfig{}, errors.New("choose update_package_dir or update_package_path, not both")
	}
	return cfg, nil
}

func NormalizeLocalUpdateConfigText(cfg LocalUpdateConfig) string {
	cfg.Distribute = normalizePaths(cfg.Distribute)
	cfg.Include = normalizePaths(cfg.Include)
	cfg.Exclude = normalizePaths(cfg.Exclude)
	cfg.UpdatePackageDir = strings.TrimSpace(cfg.UpdatePackageDir)
	cfg.UpdatePackagePath = strings.TrimSpace(cfg.UpdatePackagePath)
	data, _ := toml.Marshal(cfg)
	return strings.TrimSpace(string(data)) + "\n"
}

func CheckLocalPackage(cfg LocalUpdateConfig) (CheckResult, error) {
	path, err := selectPackage(cfg)
	if err != nil {
		return CheckResult{}, err
	}
	prepared, cleanup, err := preparePackage(path, false)
	if err != nil {
		return CheckResult{}, err
	}
	defer cleanup()
	result, err := comparePackage(cfg, prepared)
	result.PackagePath = path
	result.CheckID = checkFingerprint(cfg, result)
	return result, err
}

func StartLocalUpdate(cfg LocalUpdateConfig, options StartOptions) (ApplyResult, error) {
	if options.ExpectedCheckID == "" {
		return ApplyResult{}, errors.New("check for updates before applying")
	}
	path, err := selectPackage(cfg)
	if err != nil {
		return ApplyResult{}, err
	}
	prepared, cleanup, err := preparePackage(path, true)
	if err != nil {
		return ApplyResult{}, err
	}
	result, err := comparePackage(cfg, prepared)
	if err != nil {
		cleanup()
		return ApplyResult{}, err
	}
	result.PackagePath = path
	if checkFingerprint(cfg, result) != options.ExpectedCheckID {
		cleanup()
		return ApplyResult{}, errors.New("update package, configuration or installations changed; check again")
	}
	return startPreparedUpdate(prepared, cleanup, result, options)
}

func startPreparedUpdate(prepared preparedPackage, cleanup func(), result CheckResult, options StartOptions) (ApplyResult, error) {
	if len(options.SelectedTargets) > 0 {
		selected := map[string]bool{}
		for _, p := range options.SelectedTargets {
			selected[canonicalPath(p)] = true
		}
		for i := range result.Targets {
			result.Targets[i].NeedsUpdate = result.Targets[i].NeedsUpdate && selected[result.Targets[i].Path]
		}
		result.HasUpdate = false
		for _, target := range result.Targets {
			result.HasUpdate = result.HasUpdate || target.NeedsUpdate
		}
	}
	applyResult := ApplyResult{
		Targets:   append([]TargetStatus(nil), result.Targets...),
		HasUpdate: result.HasUpdate,
	}
	if !result.HasUpdate {
		applyResult.Skipped = len(result.Targets)
		applyResult.Message = "当前不需要更新"
		cleanup()
		return applyResult, nil
	}
	targets := replaceTargetsFromCheckResult(result)
	applyResult.Skipped = len(result.Targets) - len(targets)
	if len(targets) == 0 {
		applyResult.Message = "当前不需要更新"
		applyResult.Skipped = len(result.Targets)
		cleanup()
		return applyResult, nil
	}
	if runtime.GOOS == "windows" {
		if err := validateWindowsUpdateTargets(targets); err != nil {
			cleanup()
			return ApplyResult{}, err
		}
	}
	plan := ApplyPlan{
		WaitPID:           options.CurrentPID,
		RestartExecutable: strings.TrimSpace(options.CurrentExecutable),
		RestartArgs:       append([]string(nil), options.RestartArgs...),
		RestartWorkingDir: strings.TrimSpace(options.WorkingDir),
		RestartEnv:        append([]string(nil), options.Environment...),
		MainSourcePath:    prepared.MainPath,
		UpdaterSourcePath: prepared.UpdaterPath,
		Targets:           targets,
	}
	planPath := filepath.Join(prepared.Root, "apply-plan.json")
	if strings.TrimSpace(plan.RestartExecutable) != "" {
		plan.RestartSignalPath = filepath.Join(prepared.Root, "restart-ready.flag")
		if err := launchRestartWatcher(prepared.Root, plan.RestartSignalPath, options); err != nil {
			cleanup()
			return ApplyResult{}, err
		}
	}
	if err := writeJSON(planPath, plan); err != nil {
		cleanup()
		return ApplyResult{}, err
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(prepared.MainPath, 0755)
		_ = os.Chmod(prepared.UpdaterPath, 0755)
	}
	if runtime.GOOS == "windows" {
		if err := startUpdaterWindows(prepared.UpdaterPath, planPath, targets); err != nil {
			cleanup()
			return ApplyResult{}, err
		}
	} else {
		cmd := exec.Command(prepared.UpdaterPath, "apply-plan", planPath)
		cmd.Dir = prepared.Root
		if len(options.Environment) > 0 {
			cmd.Env = append([]string(nil), options.Environment...)
		}
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			cleanup()
			return ApplyResult{}, err
		}
	}
	applyResult.Updated = len(targets)
	applyResult.Restarting = true
	applyResult.Message = fmt.Sprintf("已启动 updater，准备更新 %d 个程序并重启当前实例", applyResult.Updated)
	return applyResult, nil
}

func RunApplyPlan(planPath string) error {
	data, err := os.ReadFile(planPath)
	if err != nil {
		return err
	}
	var plan ApplyPlan
	if err := json.Unmarshal(data, &plan); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		if err := validateWindowsUpdateTargets(plan.Targets); err != nil {
			return err
		}
	}
	if plan.WaitPID > 0 {
		if err := waitForPIDExit(plan.WaitPID); err != nil {
			return err
		}
	}
	var failures []error
	for _, target := range plan.Targets {
		if target.ExpectedHash != "" {
			hash, err := fileSHA256(target.MainDest)
			updaterHash, _ := fileSHA256(target.UpdaterDest)
			if err != nil || hash != target.ExpectedHash || updaterHash != target.ExpectedUpdaterHash {
				failures = append(failures, fmt.Errorf("installation changed after check: %s", target.MainDest))
				continue
			}
		}
		if err := replaceFileFromSource(target.MainDest, plan.MainSourcePath); err != nil {
			failures = append(failures, fmt.Errorf("failed to replace %s (another instance may still be running): %w", target.MainDest, err))
			continue
		}
		if strings.TrimSpace(target.UpdaterDest) != "" {
			if err := replaceFileFromSource(target.UpdaterDest, plan.UpdaterSourcePath); err != nil {
				failures = append(failures, fmt.Errorf("failed to replace %s: %w", target.UpdaterDest, err))
			}
		}
	}
	updateErr := errors.Join(failures...)
	if updateErr != nil {
		// GUI-subsystem Windows updaters have no visible stderr. Keep a report
		// beside the original application as well as in the unique staging folder.
		report := []byte(updateErr.Error() + "\n")
		_ = os.WriteFile(filepath.Join(filepath.Dir(planPath), "update-error.log"), report, 0644)
		if plan.RestartExecutable != "" {
			logDir := filepath.Join(filepath.Dir(plan.RestartExecutable), "echogallery-data")
			if os.MkdirAll(logDir, 0755) == nil {
				_ = os.WriteFile(filepath.Join(logDir, "update-error.log"), report, 0644)
			}
		}
	}
	if strings.TrimSpace(plan.RestartSignalPath) != "" {
		if err := os.WriteFile(plan.RestartSignalPath, []byte("ok\n"), 0644); err != nil {
			return fmt.Errorf("failed to signal restart readiness: %w", err)
		}
		return updateErr
	}
	if strings.TrimSpace(plan.RestartExecutable) == "" {
		return updateErr
	}
	env := append([]string(nil), plan.RestartEnv...)
	if len(env) == 0 {
		env = os.Environ()
	}
	env = append(env, RestartDelayEnv+"=1200")
	cmd := exec.Command(plan.RestartExecutable, plan.RestartArgs...)
	cmd.Dir = plan.RestartWorkingDir
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return errors.Join(updateErr, cmd.Start())
}

func launchRestartWatcher(stageRoot string, signalPath string, options StartOptions) error {
	if strings.TrimSpace(signalPath) == "" || strings.TrimSpace(options.CurrentExecutable) == "" {
		return nil
	}
	scriptPath := filepath.Join(stageRoot, restartWatcherFileName())
	script, err := buildRestartWatcherScript(signalPath, options)
	if err != nil {
		return err
	}
	if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		cmd := exec.Command("cmd", "/C", scriptPath)
		cmd.Dir = strings.TrimSpace(options.WorkingDir)
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Start()
	}
	cmd := exec.Command("/bin/sh", scriptPath)
	cmd.Dir = strings.TrimSpace(options.WorkingDir)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Start()
}

func restartWatcherFileName() string {
	if runtime.GOOS == "windows" {
		return "restart-watcher.cmd"
	}
	return "restart-watcher.sh"
}

func buildRestartWatcherScript(signalPath string, options StartOptions) (string, error) {
	if runtime.GOOS == "windows" {
		return buildWindowsRestartWatcherScript(signalPath, options), nil
	}
	return buildUnixRestartWatcherScript(signalPath, options), nil
}

func buildUnixRestartWatcherScript(signalPath string, options StartOptions) string {
	exe := shellQuote(strings.TrimSpace(options.CurrentExecutable))
	wd := shellQuote(strings.TrimSpace(options.WorkingDir))
	args := make([]string, 0, len(options.RestartArgs))
	for _, arg := range options.RestartArgs {
		args = append(args, shellQuote(arg))
	}
	return fmt.Sprintf(`#!/bin/sh
signal=%s
while [ ! -f "$signal" ]; do
  sleep 1
done
cd %s || exit 1
exec %s %s
`, shellQuote(signalPath), wd, exe, strings.Join(args, " "))
}

func buildWindowsRestartWatcherScript(signalPath string, options StartOptions) string {
	wd := strings.TrimSpace(options.WorkingDir)
	restartCmd := windowsCommandArg(strings.TrimSpace(options.CurrentExecutable))
	args := make([]string, 0, len(options.RestartArgs))
	for _, arg := range options.RestartArgs {
		args = append(args, windowsCommandArg(arg))
	}
	if len(args) > 0 {
		restartCmd += " " + strings.Join(args, " ")
	}
	lines := []string{
		"@echo off",
		fmt.Sprintf("set \"EG_SIGNAL=%s\"", signalPath),
		":wait_restart",
		"if exist \"%EG_SIGNAL%\" goto do_restart",
		"ping -n 2 127.0.0.1 >nul",
		"goto wait_restart",
		":do_restart",
	}
	if strings.TrimSpace(wd) != "" {
		lines = append(lines, fmt.Sprintf("cd /d \"%s\"", wd))
	}
	lines = append(lines, "start \"EchoGallery\" /b /wait "+restartCmd, "exit /b")
	return strings.Join(lines, "\r\n") + "\r\n"
}

func shellQuote(value string) string {
	if value == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func comparePackage(cfg LocalUpdateConfig, prepared preparedPackage) (CheckResult, error) {
	targets, warnings := DiscoverTargets(cfg)
	result := CheckResult{
		PackageVersion: prepared.Version, PackageVersionCode: prepared.VersionCode,
		PackageUpdaterHash: prepared.UpdaterHash,
		PackagePath:        cfg.UpdatePackagePath, PackageBinaryName: prepared.MainBinaryName,
		PackageUpdaterName: prepared.UpdaterBinName, PackageHash: prepared.MainHash,
		Targets: targets, Warnings: warnings,
	}
	return comparePreparedTargets(result, prepared, false)
}

func comparePreparedTargets(result CheckResult, prepared preparedPackage, versionOnly bool) (CheckResult, error) {
	result.Compared, result.Updatable, result.SkippedMissing = 0, 0, 0
	for i := range result.Targets {
		status := &result.Targets[i]
		status.PackageHash = prepared.MainHash
		status.PackageBinaryName = prepared.MainBinaryName
		status.PackageUpdater = prepared.UpdaterBinName
		if !status.Exists {
			result.SkippedMissing++
			continue
		}
		result.Compared++
		if versionOnly && !status.NeedsUpdate {
			continue
		}
		status.CurrentUpdater = filepath.Join(filepath.Dir(status.Path), prepared.UpdaterBinName)
		currentHash, err := fileSHA256(status.Path)
		if err != nil {
			return CheckResult{}, err
		}
		status.CurrentHash = currentHash
		status.CurrentUpdaterHash, _ = fileSHA256(status.CurrentUpdater)
		if !versionOnly {
			status.NeedsUpdate = (currentHash != prepared.MainHash || status.CurrentUpdaterHash != prepared.UpdaterHash) &&
				!isDowngrade(prepared.Version, prepared.VersionCode, status.CurrentVersion, status.CurrentVersionCode)
		}
		if status.NeedsUpdate {
			result.Updatable++
		}
	}

	result.HasUpdate = result.Updatable > 0
	if result.HasUpdate && runtime.GOOS == "windows" {
		if err := validateWindowsUpdateTargets(replaceTargetsFromCheckResult(result)); err != nil {
			result.Blocked = true
			result.HasUpdate = false
			result.Message = err.Error()
			return result, nil
		}
	}
	if result.HasUpdate {
		result.Message = fmt.Sprintf("检测到 %d 个程序可更新", result.Updatable)
	} else {
		result.Message = "当前不需要更新"
	}
	return result, nil
}

func replaceTargetsFromCheckResult(result CheckResult) []ReplaceTarget {
	targets := make([]ReplaceTarget, 0, len(result.Targets))
	for _, target := range result.Targets {
		if !target.Exists || !target.NeedsUpdate || strings.TrimSpace(target.CurrentBinary) == "" {
			continue
		}
		targets = append(targets, ReplaceTarget{
			RequestedPath: target.Path, ExpectedHash: target.CurrentHash, ExpectedUpdaterHash: target.CurrentUpdaterHash,
			MainDest:    target.CurrentBinary,
			UpdaterDest: target.CurrentUpdater,
		})
	}
	return targets
}

func preparePackage(packagePath string, keepStage bool) (preparedPackage, func(), error) {
	root, persistent, cleanup, err := materializePackageRoot(strings.TrimSpace(packagePath), keepStage)
	if err != nil {
		return preparedPackage{}, nil, err
	}
	mainPath, mainName, err := findBinaryRecursive(root, mainBinaryCandidates())
	if err != nil {
		cleanup()
		return preparedPackage{}, nil, err
	}
	updaterPath, updaterName, err := findBinaryRecursive(root, updaterBinaryCandidates())
	if err != nil {
		cleanup()
		return preparedPackage{}, nil, err
	}
	hash, err := fileSHA256(mainPath)
	if err != nil {
		cleanup()
		return preparedPackage{}, nil, err
	}
	if filepath.Dir(mainPath) != filepath.Dir(updaterPath) {
		cleanup()
		return preparedPackage{}, nil, errors.New("package executables must share a directory")
	}
	for _, binary := range []struct {
		path    string
		updater bool
	}{{mainPath, false}, {updaterPath, true}} {
		if err := validateBinary(binary.path, binary.updater); err != nil {
			cleanup()
			return preparedPackage{}, nil, err
		}
	}
	updaterHash, err := fileSHA256(updaterPath)
	if err != nil {
		cleanup()
		return preparedPackage{}, nil, err
	}
	version := binaryVersion(mainPath)
	versionCode := binaryBuildSetting(mainPath, "VersionCode")
	manifestPath := filepath.Join(filepath.Dir(mainPath), ManifestName)
	if f, err := os.Open(manifestPath); err == nil {
		manifest, manifestErr := decodeManifest(f)
		f.Close()
		if manifestErr != nil {
			cleanup()
			return preparedPackage{}, nil, manifestErr
		}
		if manifest.Files[mainName] != hash || manifest.Files[updaterName] != updaterHash {
			cleanup()
			return preparedPackage{}, nil, errors.New("package executable checksum mismatch")
		}
		if version != "" && version != manifest.Version {
			cleanup()
			return preparedPackage{}, nil, errors.New("manifest version does not match executable")
		}
		if manifest.VersionCode != "" && manifest.VersionCode != versionCode {
			cleanup()
			return preparedPackage{}, nil, errors.New("manifest build code does not match executable")
		}
		version = manifest.Version
		if manifest.VersionCode != "" {
			versionCode = manifest.VersionCode
		}
	} else if !os.IsNotExist(err) {
		cleanup()
		return preparedPackage{}, nil, err
	}

	if keepStage {
		// Never run the updater from a distribution directory: it might also be
		// a replacement target, and separate instances need separate signals.
		stage, err := os.MkdirTemp("", "echogallery-apply-*")
		if err != nil {
			cleanup()
			return preparedPackage{}, nil, err
		}
		for _, file := range []struct{ source, name string }{{mainPath, mainName}, {updaterPath, updaterName}} {
			data, err := os.ReadFile(file.source)
			if err == nil {
				err = os.WriteFile(filepath.Join(stage, file.name), data, 0755)
			}
			if err != nil {
				_ = os.RemoveAll(stage)
				cleanup()
				return preparedPackage{}, nil, err
			}
		}
		stagedMain, err := fileSHA256(filepath.Join(stage, mainName))
		stagedUpdater, updaterErr := fileSHA256(filepath.Join(stage, updaterName))
		if err != nil || updaterErr != nil || stagedMain != hash || stagedUpdater != updaterHash {
			_ = os.RemoveAll(stage)
			cleanup()
			return preparedPackage{}, nil, errors.New("package changed while staging; check again")
		}
		root, mainPath, updaterPath = stage, filepath.Join(stage, mainName), filepath.Join(stage, updaterName)
		persistent = true
		previousCleanup := cleanup
		cleanup = func() { previousCleanup(); _ = os.RemoveAll(stage) }
	}
	return preparedPackage{
		Root:           root,
		MainPath:       mainPath,
		UpdaterPath:    updaterPath,
		MainBinaryName: mainName,
		UpdaterBinName: updaterName,
		MainHash:       hash, UpdaterHash: updaterHash, Version: version, VersionCode: versionCode,
		PersistentStage: persistent,
	}, cleanup, nil
}

func materializePackageRoot(packagePath string, keepStage bool) (string, bool, func(), error) {
	if packagePath == "" {
		return "", false, nil, errors.New("update package path is empty")
	}
	info, err := os.Stat(packagePath)
	if err != nil {
		return "", false, nil, err
	}
	if info.IsDir() {
		return packagePath, true, func() {}, nil
	}
	stageDir, err := os.MkdirTemp("", "echogallery-update-*")
	if err != nil {
		return "", false, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(stageDir) }
	lower := strings.ToLower(packagePath)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		err = extractZipToDir(packagePath, stageDir)
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		err = extractTarGzToDir(packagePath, stageDir)
	default:
		err = fmt.Errorf("unsupported update package format: %s", filepath.Base(packagePath))
	}
	if err != nil {
		cleanup()
		return "", false, nil, err
	}
	return stageDir, true, cleanup, nil
}

func extractZipToDir(path, dir string) error {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer reader.Close()
	for _, file := range reader.File {
		targetPath, err := safeArchivePath(dir, file.Name)
		if err != nil {
			return err
		}
		if file.Mode()&os.ModeSymlink != 0 || (!file.FileInfo().IsDir() && !file.Mode().IsRegular()) {
			return errors.New("unsupported archive entry type")
		}
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
			return err
		}
		rc, err := file.Open()
		if err != nil {
			return err
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			return err
		}
		if err := os.WriteFile(targetPath, data, file.Mode()); err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			_ = os.Chmod(targetPath, 0755)
		}
	}
	return nil
}

func extractTarGzToDir(path, dir string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		targetPath, err := safeArchivePath(dir, header.Name)
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeDir && header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			return errors.New("unsupported archive entry type")
		}
		if header.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
			return err
		}
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, reader); err != nil {
			return err
		}
		mode := os.FileMode(0644)
		if header.FileInfo().Mode() != 0 {
			mode = header.FileInfo().Mode()
		}
		if err := os.WriteFile(targetPath, buf.Bytes(), mode); err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			_ = os.Chmod(targetPath, 0755)
		}
	}
}

func findBinaryRecursive(root string, names []string) (string, string, error) {
	nameSet := make(map[string]struct{}, len(names))
	for _, name := range names {
		nameSet[strings.ToLower(name)] = struct{}{}
	}
	var foundPath string
	var foundName string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("package contains symlink")
		}
		base := strings.ToLower(filepath.Base(path))
		if _, ok := nameSet[base]; !ok {
			return nil
		}
		if foundPath != "" {
			return errors.New("package contains multiple matching executables")
		}
		foundPath = path
		foundName = filepath.Base(path)
		return nil
	})
	if err == nil && foundPath != "" {
		return foundPath, foundName, nil
	}
	if err != nil {
		return "", "", err
	}
	return "", "", fmt.Errorf("required binary not found under %s", root)
}

func normalizePaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, item := range paths {
		path := strings.TrimSpace(item)
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

func resolveTargetBinaryPaths(targetPath string, isDir bool, mainBinaryName string, updaterBinaryName string) (string, string) {
	if isDir {
		return filepath.Join(targetPath, mainBinaryName), filepath.Join(targetPath, updaterBinaryName)
	}
	return targetPath, filepath.Join(filepath.Dir(targetPath), updaterBinaryName)
}

func mainBinaryCandidates() []string {
	return []string{MainBinaryBaseName, MainBinaryBaseName + ".exe"}
}

func updaterBinaryCandidates() []string {
	return []string{UpdaterBinaryBaseName, UpdaterBinaryBaseName + ".exe"}
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func replaceFileFromSource(dest string, sourcePath string) error {
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		return err
	}
	return replaceFileAtomic(dest, data)
}

func replaceFileAtomic(dest string, src []byte) error {
	if info, err := os.Stat(dest); err == nil && info.IsDir() {
		return fmt.Errorf("update target is a directory: %s", dest)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".eg-update-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(src); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(tmpName, 0755)
	}
	if runtime.GOOS != "windows" {
		return os.Rename(tmpName, dest)
	}
	backup := tmpName + ".previous"
	if err := os.Rename(dest, backup); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		_ = os.Rename(backup, dest)
		return err
	}
	_ = os.Remove(backup)
	return nil
}

func validateWindowsUpdateTargets(targets []ReplaceTarget) error {
	for _, target := range targets {
		for _, path := range []string{target.MainDest, target.UpdaterDest} {
			if strings.TrimSpace(path) == "" || !isWindowsProtectedInstallPath(path) {
				continue
			}
			return fmt.Errorf("当前安装位置受 Windows UWP/MSIX 保护，无法由应用自身覆盖：%s。请使用便携版并将 EchoGallery 解压到可写目录后再更新；Microsoft Store 版本请通过 Store 更新", path)
		}
	}
	return nil
}

func isWindowsProtectedInstallPath(path string) bool {
	normalized := strings.TrimSpace(path)
	if normalized == "" {
		return false
	}
	normalized = strings.ReplaceAll(normalized, "/", `\`)
	for strings.HasPrefix(normalized, `\\?\`) {
		normalized = strings.TrimPrefix(normalized, `\\?\`)
	}
	for _, part := range strings.FieldsFunc(normalized, func(r rune) bool {
		return r == '\\' || r == '/'
	}) {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "windowsapps", "modifiablewindowsapps", "systemapps":
			return true
		}
	}
	return false
}

func writeJSON(path string, payload any) error {
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}
