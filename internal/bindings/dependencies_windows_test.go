//go:build windows && (amd64 || arm64)

package bindings

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/bstkhq/go-ffmpeg-ffi/internal/abi"
	"github.com/bstkhq/go-ffmpeg-ffi/internal/dynlib"
)

func TestWindowsNativeDependencyUsesActualImport(t *testing.T) {
	compiler, err := exec.LookPath("gcc")
	if err != nil {
		if os.Getenv("GITHUB_ACTIONS") != "" {
			t.Fatal("native Windows CI requires gcc for the dependency regression")
		}
		t.Skip("gcc is needed to build native import fixtures")
	}
	for _, dependencyName := range []string{"swresample-4", "swresample"} {
		for _, dependencyVersion := range []uint32{version(4, 7, 100), version(4, 12, 100)} {
			t.Run(fmt.Sprintf("%s/%d", dependencyName, dependencyVersion), func(t *testing.T) {
				dir := t.TempDir()
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
				build := func(name, source string, arguments ...string) {
					t.Helper()
					path := filepath.Join(dir, name+".c")
					if err := os.WriteFile(path, []byte(source), 0600); err != nil {
						t.Fatal(err)
					}
					args := append([]string{"-shared", path, "-o", filepath.Join(dir, name+".dll")}, arguments...)
					if output, err := exec.Command(compiler, args...).CombinedOutput(); err != nil {
						t.Fatalf("gcc %s: %v\n%s", name, err, output)
					}
				}
				build(dependencyName, fmt.Sprintf("__declspec(dllexport) unsigned swresample_version(void) { return %du; }\n__declspec(dllexport) int swr_probe(void) { return 1; }", dependencyVersion),
					"-Wl,--out-implib,"+filepath.Join(dir, "libswresample.a"))
				build("minimal", "__declspec(dllexport) int probe(void) { return 1; }")
				build("importing", "__declspec(dllimport) int swr_probe(void);\n__declspec(dllexport) int probe(void) { return swr_probe(); }",
					"-L"+dir, "-lswresample")

				for _, imported := range []bool{false, true} {
					name := "minimal"
					if imported {
						name = "importing"
					}
					handle, err := dynlib.Open(filepath.Join(dir, name+".dll"))
					if err != nil {
						t.Fatal(err)
					}
					func() {
						defer dynlib.Close(handle)
						versionFn, err := nativeSWResampleVersion(handle)
						if err != nil {
							t.Fatal(err)
						}
						if imported {
							if versionFn == nil || versionFn() != dependencyVersion {
								t.Fatal("did not resolve the actual imported DLL")
							}
						} else if versionFn != nil {
							t.Fatal("minimal core adopted an unrelated DLL from PATH")
						}
						for _, family := range []int{5, 6} {
							layout, _ := abi.ForFFmpegMajor(family)
							core := coreLibraries{avcodec: loadedLibrary{handle: handle}, avformat: loadedLibrary{handle: handle}, layout: layout}
							err := validateCoreDependencies(systemLoader, core)
							mixed := imported && (family == 5) != (dependencyVersion == version(4, 7, 100))
							if mixed && !errors.Is(err, abi.ErrUnsupported) {
								t.Fatalf("family %d accepted mixed dependency: %v", family, err)
							}
							if !mixed && err != nil {
								t.Fatalf("family %d rejected coherent/minimal core: %v", family, err)
							}
						}
					}()
				}
			})
		}
	}
}
