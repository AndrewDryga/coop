// installshellcheck installs only the reviewed ShellCheck release asset for this host, the way
// tools/installtrivy installs the image scanner.
package main

import (
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"

	"github.com/AndrewDryga/coop/tools/internal/releaseasset"
)

//go:embed checksums.txt
var checksums string

func main() {
	version := flag.String("version", "", "reviewed version from Make")
	dest := flag.String("dest", "", "installation path")
	flag.Parse()
	asset, err := releaseAsset(*version, runtime.GOOS, runtime.GOARCH)
	if err == nil {
		err = asset.Install(*dest)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("Installed ShellCheck", *version, "at", *dest)
}

func releaseAsset(version, goos, goarch string) (releaseasset.Asset, error) {
	arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[goarch]
	if (goos != "linux" && goos != "darwin") || arch == "" || version == "" {
		return releaseasset.Asset{}, errors.New("unsupported host, or missing version")
	}
	return releaseasset.Asset{
		Tool: "ShellCheck",
		URL: "https://github.com/koalaman/shellcheck/releases/download/v" + version +
			"/shellcheck-v" + version + "." + goos + "." + arch + ".tar.gz",
		Checksums:  checksums,
		Member:     "shellcheck-v" + version + "/shellcheck",
		MaxArchive: 100 << 20,
		MaxBinary:  200 << 20,
	}, nil
}
