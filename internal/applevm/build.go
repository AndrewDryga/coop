// Package applevm prepares Coop's private Apple Container boot assets.
// Only the tagged Apple init layer, embedded sources and verified Linux
// archive enter these builds. No checkout or provider state is mounted.
package applevm

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/fsimage"
	"github.com/AndrewDryga/coop/internal/runtime"
)

//go:embed config
var config []byte

//go:embed kernel.sh
var script []byte

//go:embed init/main_linux.go
var wrapper []byte

const (
	base    = "ghcr.io/apple/containerization/vminit:0.54.0"
	layer   = "e95fdac57a28e0f5e8b29e1c9514735fd9f6db2b869a29ff74407dc11d8fe786"
	builder = "docker.io/library/debian@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979"
)

type Boot struct{ Kernel, Image, ImageID string }

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func check(dir string, data []byte) bool {
	b, err := os.ReadFile(dir)
	return err == nil && bytes.Equal(data, b)
}

func prepare(ctx context.Context, rt runtime.Runtime, out io.Writer, args ...string) error {
	code, err := rt.RunInterruptible(ctx, nil, out, out, args...)
	if err != nil || code != 0 {
		return errors.Join(fmt.Errorf("the Apple Container %s command exited %d", args[0], code), err)
	}
	return nil
}

func initImage() string {
	return "coop-vminit:" + digest([]byte(layer + fsimage.Fingerprint() + digest(wrapper) + suffix))[:32]
}

func Ensure(ctx context.Context, rt runtime.Runtime, local string, out io.Writer) (Boot, error) {
	return ensure(ctx, rt, local, out, func(message string) { fmt.Fprintln(out, message) })
}

// EnsureForLaunch reports the slow first-run steps without mixing compiler
// output into the box's terminal or an editor's protocol stream.
func EnsureForLaunch(ctx context.Context, rt runtime.Runtime, local string, progress func(string)) (Boot, error) {
	return ensure(ctx, rt, local, io.Discard, progress)
}

func ensure(ctx context.Context, rt runtime.Runtime, local string, out io.Writer, progress func(string)) (Boot, error) {
	if !rt.AppleReady() || !filepath.IsAbs(local) {
		return Boot{}, errors.New("the Apple Container boot assets need a private state directory")
	}
	dir := filepath.Join(local, "apple-vm")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return Boot{}, err
	}
	kernel := filepath.Join(dir, "Image-"+kernelHash[:32])
	image := initImage()
	if verifyKernel(kernel) != nil {
		progress("Building the Apple Container kernel with filesystem protection (first run)")
		if err := buildKernel(ctx, rt, dir, kernel, out); err != nil {
			return Boot{}, err
		}
	}
	record := filepath.Join(dir, strings.TrimPrefix(image, "coop-vminit:")+".id")
	id := rt.ImageIDContext(ctx, image)
	if id == "" || !check(record, []byte(id)) {
		progress("Preparing Apple Container startup protection")
		if err := buildInit(ctx, rt, dir, image, out); err != nil {
			return Boot{}, err
		}
		id = rt.ImageIDContext(ctx, image)
		if id == "" {
			return Boot{}, errors.New("missing Apple init image after build")
		}
		if err := os.WriteFile(record, []byte(id), 0600); err != nil {
			return Boot{}, err
		}
	}
	return Boot{kernel, image, id}, nil
}

const kernelHash = "a3ae32034e9b92c95253417197b541eb6499faa75fda3f8087883c1936ab6f99"

func verifyKernel(name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != kernelHash {
		return errors.New("invalid arm64 Linux kernel")
	}
	return nil
}

func buildKernel(ctx context.Context, rt runtime.Runtime, state, name string, out io.Writer) error {
	dir, err := os.MkdirTemp(state, "kernel-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err = os.WriteFile(filepath.Join(dir, "config"), config, 0600); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(dir, "kernel.sh"), script, 0600); err != nil {
		return err
	}
	if err = prepare(ctx, rt, out, "run", "--rm", "--progress", "none", "--cpus", "6", "--memory", "6G", "-v", dir+":/out", builder, "sh", "/out/kernel.sh"); err != nil {
		return err
	}
	src := filepath.Join(dir, "Image")
	if err = verifyKernel(src); err != nil {
		return err
	}
	return os.Rename(src, name)
}

const suffix = `
RUN apt-get update && apt-get install -y --no-install-recommends nftables \
 && mkdir -p /out/usr/sbin && cp /usr/sbin/nft /out/usr/sbin/ \
 && ldd /usr/sbin/nft | awk '/=> \// { print $3 } $1 ~ /^\// { print $1 }' \
    | while read -r library; do cp -L --parents "$library" /out/ || exit 1; done
COPY wrapper.go .
RUN mkdir -p /out/sbin && CGO_ENABLED=0 go build -trimpath -o /out/sbin/vmexec wrapper.go
FROM scratch
ADD init.tar.gz /
COPY vmexec.real /sbin/vmexec.real
COPY --from=build /out/ /
`

// The upstream image uses a compressed layer whose diff ID cannot be
// imported by BuildKit. Verify the compressed bytes before extracting it.
func member(r io.Reader, name string, limit int64) ([]byte, error) {
	t := tar.NewReader(r)
	for {
		h, err := t.Next()
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		if strings.TrimPrefix(h.Name, "./") != name {
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > limit {
			return nil, errors.New("invalid Apple init member")
		}
		return io.ReadAll(t)
	}
}

func unpackInit(dir string) error {
	f, err := os.Open(filepath.Join(dir, "base.tar"))
	if err != nil {
		return err
	}
	defer f.Close()
	body, err := member(f, "blobs/sha256/"+layer, 128<<20)
	if err != nil {
		return err
	}
	if digest(body) != layer {
		return errors.New("unexpected Apple init layer")
	}
	gz, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer gz.Close()
	real, err := member(gz, "sbin/vmexec", 128<<20)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(dir, "vmexec.real"), real, 0755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "init.tar.gz"), body, 0600)
}

func buildInit(ctx context.Context, rt runtime.Runtime, state, image string, out io.Writer) error {
	dir, err := os.MkdirTemp(state, "init-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if rt.ImageIDContext(ctx, base) == "" {
		if err = prepare(ctx, rt, out, "image", "pull", base); err != nil {
			return err
		}
	}
	if err = prepare(ctx, rt, out, "image", "save", "-o", filepath.Join(dir, "base.tar"), base); err != nil {
		return err
	}
	if err = unpackInit(dir); err != nil {
		return err
	}
	if err = os.Remove(filepath.Join(dir, "base.tar")); err != nil {
		return err
	}
	data, err := fsimage.Context()
	if err != nil {
		return err
	}
	t := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := t.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		body, err := io.ReadAll(t)
		if err != nil {
			return err
		}
		if h.Name == "Dockerfile" {
			recipe, _, ok := strings.Cut(string(body), "\nFROM scratch")
			if !ok {
				return errors.New("unexpected filesystem build recipe")
			}
			recipe = strings.Replace(recipe, "COPY . .", "COPY cmd cmd\nCOPY internal internal\nCOPY go.mod go.sum LICENSE ./", 1)
			recipe = strings.Replace(recipe, "&& gcc -O2", "&& gcc -DFS_VM -O2", 1)
			body = []byte(recipe + suffix)
		}
		dest := filepath.Join(dir, h.Name)
		if err = os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		if err = os.WriteFile(dest, body, 0600); err != nil {
			return err
		}
	}
	if err = os.WriteFile(filepath.Join(dir, "wrapper.go"), wrapper, 0600); err != nil {
		return err
	}
	return prepare(ctx, rt, out, "build", "--progress", "plain", "-t", image, dir)
}
