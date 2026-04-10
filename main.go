package main

import (
	"flag"
	"log"
	"log/slog"
	"os"

	"github.com/a1k0u/kustomize-layout/layout"
)

var (
	flagRootDir  = flag.String("root", "", "Path to the root directory containing kustomization files")
	flagBuildDir = flag.String("build", "", "Path for the directory where kustomize build will be executed")

	flagGenerateResources = flag.Bool("generate-resources", false, "Generate resources fields in kustomization.yaml files if they are empty, if no file exists, it will be created")
	flagGeneratePatches   = flag.Bool("generate-patches", false, "Generate patches fields in kustomization.yaml files if they are empty with YAML files from the same directory")
)

func main() {
	flag.Parse()

	if *flagRootDir == "" {
		log.Fatal("Error: --root flag is required")
	}

	if *flagBuildDir == "" {
		log.Fatal("Error: --build flag is required")
	}

	sl := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	}))
	result, err := layout.Build(*flagRootDir, *flagBuildDir, layout.Options{
		GenerateResources: *flagGenerateResources,
		GeneratePatches:   *flagGeneratePatches,
		Logger:            sl,
	})
	if err != nil {
		log.Fatalf("Error: %v", err)
	}

	if _, err := os.Stdout.Write(result); err != nil {
		log.Fatalf("Error: writing output: %v", err)
	}
}
