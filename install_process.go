package yarninstall

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/paketo-buildpacks/packit/v2/fs"
	"github.com/paketo-buildpacks/packit/v2/pexec"
	"github.com/paketo-buildpacks/packit/v2/scribe"
)

//go:generate faux --interface Summer --output fakes/summer.go
type Summer interface {
	Sum(paths ...string) (string, error)
}

//go:generate faux --interface Executable --output fakes/executable.go
type Executable interface {
	Execute(pexec.Execution) error
}

type YarnInstallProcess struct {
	executable Executable
	summer     Summer
	logger     scribe.Emitter
}

func NewYarnInstallProcess(executable Executable, summer Summer, logger scribe.Emitter) YarnInstallProcess {
	return YarnInstallProcess{
		executable: executable,
		summer:     summer,
		logger:     logger,
	}
}

func (ip YarnInstallProcess) ShouldRun(workingDir string, metadata map[string]interface{}) (run bool, sha string, err error) {
	return shouldRun(workingDir, metadata, ip.summer, ip.logger, func() ([]byte, error) {
		buffer := bytes.NewBuffer(nil)
		if execErr := ip.executable.Execute(pexec.Execution{
			Args:   []string{"config", "list", "--silent"},
			Stdout: buffer,
			Stderr: buffer,
			Dir:    workingDir,
		}); execErr != nil {
			return nil, fmt.Errorf("failed to execute yarn config output:\n%s\nerror: %s", buffer.String(), execErr)
		}
		buffer.WriteString(os.Getenv("NODE_ENV"))
		return buffer.Bytes(), nil
	}, nil)
}

func shouldRun(workingDir string, metadata map[string]interface{}, summer Summer, logger scribe.Emitter, configContent func() ([]byte, error), optionalFiles []string) (run bool, sha string, err error) {
	logger.Subprocess("Process inputs:")

	_, err = os.Stat(filepath.Join(workingDir, "yarn.lock"))
	if os.IsNotExist(err) {
		logger.Action("yarn.lock -> Not found")
		logger.Break()
		return true, "", nil
	} else if err != nil {
		return true, "", fmt.Errorf("unable to read yarn.lock file: %w", err)
	}

	logger.Action("yarn.lock -> Found")
	logger.Break()

	content, err := configContent()
	if err != nil {
		return true, "", err
	}

	file, err := os.CreateTemp("", "config-file")
	if err != nil {
		return true, "", fmt.Errorf("failed to create temp file: %w", err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("failed to close temp file: %w", closeErr)
		}
		if removeErr := os.Remove(file.Name()); removeErr != nil && err == nil {
			err = fmt.Errorf("failed to remove temp file: %w", removeErr)
		}
	}()

	if _, writeErr := file.Write(content); writeErr != nil {
		return true, "", fmt.Errorf("failed to write temp file: %w", writeErr)
	}

	pathsToSum := []string{
		filepath.Join(workingDir, "yarn.lock"),
		filepath.Join(workingDir, "package.json"),
		file.Name(),
	}
	for _, optional := range optionalFiles {
		p := optional
		if !filepath.IsAbs(p) {
			p = filepath.Join(workingDir, p)
		}
		if _, statErr := os.Stat(p); statErr == nil {
			pathsToSum = append(pathsToSum, p)
		}
	}

	sum, err := summer.Sum(pathsToSum...)
	if err != nil {
		return true, "", fmt.Errorf("unable to sum config files: %w", err)
	}

	prevSHA, ok := metadata["cache_sha"].(string)
	if (ok && sum != prevSHA) || !ok {
		return true, sum, nil
	}

	return false, "", nil
}

func (ip YarnInstallProcess) SetupModules(workingDir, currentModulesLayerPath, nextModulesLayerPath string) (string, error) {
	if currentModulesLayerPath != "" {
		err := fs.Copy(filepath.Join(currentModulesLayerPath, "node_modules"), filepath.Join(nextModulesLayerPath, "node_modules"))
		if err != nil {
			return "", fmt.Errorf("failed to copy node_modules directory: %w", err)
		}

	} else {

		file, err := os.Lstat(filepath.Join(workingDir, "node_modules"))
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("failed to stat node_modules directory: %w", err)
			}

		}

		if file != nil && file.Mode()&os.ModeSymlink == os.ModeSymlink {
			err = os.RemoveAll(filepath.Join(workingDir, "node_modules"))
			if err != nil {
				//not tested
				return "", fmt.Errorf("failed to remove node_modules symlink: %w", err)
			}
		}

		err = os.MkdirAll(filepath.Join(workingDir, "node_modules"), os.ModePerm)
		if err != nil {
			//not directly tested
			return "", fmt.Errorf("failed to create node_modules directory: %w", err)
		}

		err = fs.Move(filepath.Join(workingDir, "node_modules"), filepath.Join(nextModulesLayerPath, "node_modules"))
		if err != nil {
			return "", fmt.Errorf("failed to move node_modules directory to layer: %w", err)
		}

		err = os.Symlink(filepath.Join(nextModulesLayerPath, "node_modules"), filepath.Join(workingDir, "node_modules"))
		if err != nil {
			return "", fmt.Errorf("failed to symlink node_modules into working directory: %w", err)
		}
	}

	return nextModulesLayerPath, nil
}

// The build process here relies on yarn install ... --frozen-lockfile note that
// even if we provide a node_modules directory we must run a 'yarn install' as
// this is the ONLY way to rebuild native extensions.
func (ip YarnInstallProcess) Execute(workingDir, modulesLayerPath string, launch bool) error {
	environment := os.Environ()
	environment = append(environment, fmt.Sprintf("PATH=%s%c%s", os.Getenv("PATH"), os.PathListSeparator, filepath.Join("node_modules", ".bin")))

	buffer := bytes.NewBuffer(nil)

	err := ip.executable.Execute(pexec.Execution{
		Args:   []string{"config", "get", "yarn-offline-mirror"},
		Stdout: buffer,
		Stderr: buffer,
		Env:    environment,
		Dir:    workingDir,
	})
	if err != nil {
		return fmt.Errorf("failed to execute yarn config output:\n%s\nerror: %s", buffer.String(), err)
	}

	installArgs := []string{"install", "--ignore-engines", "--frozen-lockfile"}

	if !launch {
		installArgs = append(installArgs, "--production", "false")
	}

	// Parse yarn config get yarn-offline-mirror output
	// in case there are any warning lines in the output like:
	// warning You don't appear to have an internet connection.
	var offlineMirrorDir string
	for _, line := range strings.Split(buffer.String(), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "/") {
			offlineMirrorDir = strings.TrimSpace(line)
			break
		}
	}
	info, err := os.Stat(offlineMirrorDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to confirm existence of offline mirror directory: %w", err)
	}

	if info != nil && info.IsDir() {
		installArgs = append(installArgs, "--offline")
	}

	installArgs = append(installArgs, "--modules-folder", filepath.Join(modulesLayerPath, "node_modules"))
	ip.logger.Subprocess("Running 'yarn %s'", strings.Join(installArgs, " "))

	err = ip.executable.Execute(pexec.Execution{
		Args:   installArgs,
		Env:    environment,
		Stdout: ip.logger.ActionWriter,
		Stderr: ip.logger.ActionWriter,
		Dir:    workingDir,
	})
	if err != nil {
		return fmt.Errorf("failed to execute yarn install: %w", err)
	}

	return nil
}
