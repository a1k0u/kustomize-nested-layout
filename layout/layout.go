package layout

import (
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

const baseDirName = "base"

type Options struct {
	GenerateResources bool
	GeneratePatches   bool
	Logger            *slog.Logger
}

func (o Options) logger() *slog.Logger {
	if o.Logger != nil {
		return o.Logger
	}
	return slog.New(slog.DiscardHandler)
}

// Build loads all YAML and kustomization files under rootDir into an in-memory
// filesystem, auto-generates missing resources/patches according to opts, and
// runs kustomize build on the buildDir subtree. It returns the rendered YAML.
// buildDir must be a subdirectory of rootDir.
func Build(rootDir, buildDir string, opts Options) ([]byte, error) {
	rootDir, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("getting absolute path for root directory: %w", err)
	}

	memFS, kustomizationDirPaths, err := loadFS(rootDir, opts)
	if err != nil {
		return nil, fmt.Errorf("building in-memory filesystem: %w", err)
	}

	if err := updateKustomizations(memFS, kustomizationDirPaths, opts); err != nil {
		return nil, fmt.Errorf("updating kustomization files: %w", err)
	}

	buildDir, err = filepath.Abs(buildDir)
	if err != nil {
		return nil, fmt.Errorf("getting absolute path for build directory: %w", err)
	}

	isSub, buildPath, err := subElem(rootDir, buildDir)
	if err != nil {
		return nil, fmt.Errorf("checking build directory: %w", err)
	}
	if !isSub {
		return nil, fmt.Errorf("build directory %s is not a subdirectory of root directory %s", buildDir, rootDir)
	}

	log := opts.logger()

	log.Debug("building kustomize", "rootDir", rootDir, "buildDir", buildDir)
	log.Debug("kustomization dir paths", "kustomizationDirPaths", kustomizationDirPaths)
	memFS.Walk(".", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}

		log.Debug("memfs file", "path", path)
		if isKustomizationFileName(info.Name()) {
			f, err := memFS.ReadFile(path)
			if err != nil {
				return fmt.Errorf("failed to read kustomization file %s: %w", path, err)
			}
			log.Debug("kustomization content", "path", path, "content", string(f))
		}

		return nil
	})

	return runKustomize(memFS, filepath.Join(buildPath, baseDirName))
}

// loadFS walks rootDir, copies all YAML and kustomization files into an
// in-memory filesystem, and returns it along with the list of directory paths
// that contain a kustomization file.
func loadFS(rootDir string, opts Options) (filesys.FileSystem, []string, error) {
	memFS := filesys.MakeFsInMemory()
	kustomizationDirPaths := make([]string, 0)

	err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}

		relDir, err := filepath.Rel(rootDir, path)
		if err != nil {
			return fmt.Errorf("failed to get relative path for %s: %w", path, err)
		}

		baseDir := filepath.Join(relDir, baseDirName)
		if err := memFS.MkdirAll(baseDir); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", baseDir, err)
		}

		entries, err := os.ReadDir(path)
		if err != nil {
			return fmt.Errorf("failed to read directory %s: %w", path, err)
		}

		hasKustomization := false
		for _, e := range entries {
			if e.IsDir() {
				continue
			}

			name := e.Name()

			if !isYamlFileName(name) && !isKustomizationFileName(name) {
				continue
			}

			if isKustomizationFileName(name) {
				hasKustomization = true
			}

			data, err := os.ReadFile(filepath.Join(path, name))
			if err != nil {
				return fmt.Errorf("failed to read file %s: %w", filepath.Join(path, name), err)
			}
			if err := memFS.WriteFile(filepath.Join(baseDir, name), data); err != nil {
				return fmt.Errorf("failed to write file %s: %w", filepath.Join(baseDir, name), err)
			}
		}

		if opts.GenerateResources && !hasKustomization {
			kustomization := &types.Kustomization{
				TypeMeta: types.TypeMeta{
					APIVersion: types.KustomizationVersion,
					Kind:       types.KustomizationKind,
				},
			}

			content, err := yaml.Marshal(kustomization)
			if err != nil {
				return fmt.Errorf("failed to marshal kustomization file: %w", err)
			}

			if err := memFS.WriteFile(filepath.Join(baseDir, "kustomization.yaml"), content); err != nil {
				return fmt.Errorf("failed to write kustomization file %s: %w", filepath.Join(baseDir, "kustomization.yaml"), err)
			}

			hasKustomization = true
		}

		if hasKustomization {
			if relDir == "." {
				relDir = ""
			}
			kustomizationDirPaths = append(kustomizationDirPaths, "/"+relDir)
		}

		return nil
	})

	return memFS, kustomizationDirPaths, err
}

// updateKustomizations walks the in-memory filesystem and populates each
// kustomization file with auto-generated resources and strategic-merge patches
// based on the directory hierarchy and the provided options.
func updateKustomizations(memFS filesys.FileSystem, kustomizationDirPaths []string, opts Options) error {
	return memFS.Walk(".", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if info.IsDir() || !isKustomizationFileName(info.Name()) {
			return nil
		}

		content, err := memFS.ReadFile(path)
		if err != nil {
			return fmt.Errorf("failed to read kustomization file %s: %w", path, err)
		}

		var kustomization types.Kustomization
		if err := yaml.Unmarshal(content, &kustomization); err != nil {
			return fmt.Errorf("failed to unmarshal kustomization file %s: %w", path, err)
		}

		if opts.GenerateResources && len(kustomization.Resources) == 0 {
			kustomizationDir := filepath.Dir(path)
			dirWithoutBase := filepath.Dir(kustomizationDir)

			nearestParentRelPath, err := findRelPathToNearestParent(dirWithoutBase, kustomizationDirPaths)
			if err != nil {
				return fmt.Errorf("failed to find nearest parent path for %s in %v: %w", dirWithoutBase, kustomizationDirPaths, err)
			}

			opts.logger().Debug("nearest parent rel path", "dirWithoutBase", dirWithoutBase, "nearestParentRelPath", nearestParentRelPath)

			if nearestParentRelPath != "" {
				kustomization.Resources = append(kustomization.Resources, nearestParentRelPath)
			} else {
				yamlFiles, err := getYamlExceptKustomization(memFS, kustomizationDir)
				if err != nil {
					return fmt.Errorf("failed to get YAML files from directory %s: %w", kustomizationDir, err)
				}
				kustomization.Resources = append(kustomization.Resources, yamlFiles...)
			}
		}

		isRootKustomization := true
		for i, resource := range kustomization.Resources {
			if !isDotsPath(resource) {
				continue
			}
			isRootKustomization = false
			kustomization.Resources[i] = filepath.Join(resource, "..", baseDirName)
		}

		if opts.GeneratePatches && len(kustomization.Patches) == 0 && !isRootKustomization {
			yamlFiles, err := getYamlExceptKustomization(memFS, filepath.Dir(path))
			if err != nil {
				return fmt.Errorf("failed to get YAML files from directory %s: %w", filepath.Dir(path), err)
			}

			for _, yamlFile := range yamlFiles {
				kustomization.Patches = append(kustomization.Patches, types.Patch{
					Path: yamlFile,
				})
			}
		}

		updatedContent, err := yaml.Marshal(&kustomization)
		if err != nil {
			return fmt.Errorf("failed to marshal updated kustomization %s: %w", path, err)
		}

		return memFS.WriteFile(path, updatedContent)
	})
}

func runKustomize(memFS filesys.FileSystem, path string) ([]byte, error) {
	kustomizer := krusty.MakeKustomizer(krusty.MakeDefaultOptions())

	resMap, err := kustomizer.Run(memFS, path)
	if err != nil {
		return nil, fmt.Errorf("running kustomize build: %w", err)
	}

	y, err := resMap.AsYaml()
	if err != nil {
		return nil, fmt.Errorf("converting kustomize output to YAML: %w", err)
	}

	return y, nil
}

func isYamlFileName(name string) bool {
	return strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml")
}

func isKustomizationFileName(name string) bool {
	return slices.Contains([]string{"kustomization.yaml", "kustomization.yml", "Kustomization"}, name)
}

func isDotsPath(path string) bool {
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		if part != ".." && part != "." && part != "" {
			return false
		}
	}
	return true
}

func getYamlExceptKustomization(fsys filesys.FileSystem, path string) ([]string, error) {
	entries, err := fsys.ReadDir(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory %s: %w", path, err)
	}

	yamlFiles := make([]string, 0)
	for _, name := range entries {
		if !fsys.IsDir(filepath.Join(path, name)) && isYamlFileName(name) && !isKustomizationFileName(name) {
			yamlFiles = append(yamlFiles, name)
		}
	}

	return yamlFiles, nil
}

func subElem(parent, sub string) (bool, string, error) {
	up := ".." + string(filepath.Separator)

	rel, err := filepath.Rel(parent, sub)
	if err != nil {
		return false, "", err
	}

	if !strings.HasPrefix(rel, up) && rel != ".." {
		return true, rel, nil
	}

	return false, "", nil
}

func findRelPathToNearestParent(child string, parents []string) (string, error) {
	if child == "" || len(parents) == 0 {
		return "", fmt.Errorf("path and paths must not be empty")
	}

	nearestParentRelPath := ""
	for _, p := range parents {
		if p == child {
			continue
		}

		if !strings.HasPrefix(child, p) {
			continue
		}

		parentRelPath, err := filepath.Rel(child, p)
		if err != nil {
			return "", fmt.Errorf("failed to get relative path: %w", err)
		}

		if nearestParentRelPath == "" || len(parentRelPath) < len(nearestParentRelPath) {
			nearestParentRelPath = parentRelPath
		}
	}

	return nearestParentRelPath, nil
}
