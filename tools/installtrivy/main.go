// installtrivy installs only the reviewed release asset for this host.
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
	fmt.Println("Installed Trivy", *version, "at", *dest)
}

func releaseAsset(version, goos, goarch string) (releaseasset.Asset, error) {
	osName := map[string]string{"linux": "Linux", "darwin": "macOS"}[goos]
	arch := map[string]string{"amd64": "64bit", "arm64": "ARM64"}[goarch]
	if osName == "" || arch == "" || version == "" {
		return releaseasset.Asset{}, errors.New("unsupported host, or missing version")
	}
	return releaseasset.Asset{
		Tool: "Trivy",
		URL: "https://github.com/aquasecurity/trivy/releases/download/v" + version +
			"/trivy_" + version + "_" + osName + "-" + arch + ".tar.gz",
		Checksums:  checksums,
		Member:     "trivy",
		MaxArchive: 150 << 20,
		MaxBinary:  300 << 20,
	}, nil
}
