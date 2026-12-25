package install

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"bedrud/internal/clioutput"
)

// resolveInstalledBinary returns the path of the currently installed bedrud binary.
// Prefers package path when present, then /usr/local/bin, then ExecStart from units.
func resolveInstalledBinary() string {
	if _, err := os.Stat(binaryPackagePath); err == nil {
		return binaryPackagePath
	}
	if _, err := os.Stat(binaryLocalPath); err == nil {
		return binaryLocalPath
	}
	// Fall back to systemd unit ExecStart if present
	if p := execStartBinary(); p != "" {
		return p
	}
	return binaryLocalPath
}

// execStartBinary returns the binary the systemd unit is configured to run,
// or "" when there is no unit or no ExecStart in it.
func execStartBinary() string {
	data, err := os.ReadFile("/etc/systemd/system/bedrud.service")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ExecStart=") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "ExecStart="))
		if len(fields) > 0 {
			return fields[0]
		}
	}
	return ""
}

// runningBinaryPath returns the binary a --skip-binary run should read its
// version from: the one the service unit actually starts, when that unit
// exists and points somewhere real.
//
// resolveInstalledBinary prefers /usr/bin, but the updater creates the
// divergent state itself — it installs to /usr/local/bin when /usr/bin is
// package-managed and repoints ExecStart there. With --skip-restart the unit
// is not refreshed either, so ExecStart is the only thing that says which
// binary is in service. Deliberately separate from resolveInstalledBinary,
// which also decides the install target and the package-managed check.
func runningBinaryPath() string {
	if p := execStartBinary(); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return resolveInstalledBinary()
}

// isPackageManaged reports whether the installed binary is owned by a package manager
// (typically /usr/bin/bedrud from apt/dnf/apk). Update must not overwrite those paths.
func isPackageManaged(path string) bool {
	clean := filepath.Clean(path)
	if clean == binaryPackagePath {
		return true
	}
	// dpkg / rpm ownership check
	if _, err := exec.LookPath("dpkg"); err == nil {
		if out, err := exec.Command("dpkg", "-S", clean).CombinedOutput(); err == nil && len(out) > 0 {
			return true
		}
	}
	if _, err := exec.LookPath("rpm"); err == nil {
		if err := exec.Command("rpm", "-qf", clean).Run(); err == nil {
			return true
		}
	}
	return false
}

// readSelfBinary returns the bytes of the currently executing bedrud binary.
func readSelfBinary() ([]byte, error) {
	selfBytes, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		execPath, errFallback := os.Executable()
		if errFallback != nil {
			return nil, fmt.Errorf("failed to get executable path: %w", errFallback)
		}
		selfBytes, err = os.ReadFile(execPath)
	}
	if err != nil || len(selfBytes) == 0 {
		return nil, fmt.Errorf("failed to read current binary: %w", err)
	}
	return selfBytes, nil
}

// sameFile reports whether two paths refer to the same inode (or same resolved path).
func sameFile(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA == nil && errB == nil && ra == rb {
		return true
	}
	sa, errA := os.Stat(a)
	sb, errB := os.Stat(b)
	if errA != nil || errB != nil {
		return false
	}
	return os.SameFile(sa, sb)
}

// installSelfBinary copies the running binary to targetPath.
// Removes the target first to avoid ETXTBSY when replacing a running binary.
func installSelfBinary(targetPath string) error {
	selfBytes, err := readSelfBinary()
	if err != nil {
		return err
	}
	return installBinaryBytes(targetPath, selfBytes)
}

// installBinaryBytes writes data to targetPath (0755), removing the target first
// to avoid ETXTBSY when replacing a running binary.
func installBinaryBytes(targetPath string, data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("empty binary data")
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return fmt.Errorf("create binary dir: %w", err)
	}
	_ = os.Remove(targetPath)
	if err := os.WriteFile(targetPath, data, 0o755); err != nil {
		return fmt.Errorf("failed to install binary to %s: %w", targetPath, err)
	}
	grantNetBindCapability(targetPath)
	return nil
}

// grantNetBindCapability lets the unprivileged bedrud user bind ports below 1024
// (80/443). systemd units get this via AmbientCapabilities; OpenRC/SysV and manual
// runs rely on the file capability set here. Best-effort: no setcap (non-Linux,
// or a filesystem without xattrs) just means low ports need root.
func grantNetBindCapability(targetPath string) {
	setcap, err := exec.LookPath("setcap")
	if err != nil {
		return
	}
	if out, err := exec.Command(setcap, "cap_net_bind_service=+ep", targetPath).CombinedOutput(); err != nil {
		clioutput.Printf("➜ Note: could not grant CAP_NET_BIND_SERVICE to %s (%v: %s)\n", targetPath, err, strings.TrimSpace(string(out)))
		clioutput.Println("  Ports below 1024 (80/443) will need root or a reverse proxy.")
	}
}

// installBinaryFile copies srcPath to targetPath using ETXTBSY-safe replace.
func installBinaryFile(targetPath, srcPath string) error {
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return fmt.Errorf("read source binary %s: %w", srcPath, err)
	}
	return installBinaryBytes(targetPath, data)
}

func runChown(userGroup, path string) error {
	if out, err := exec.Command("chown", userGroup, path).CombinedOutput(); err != nil {
		return fmt.Errorf("chown %s %s: %s: %w", userGroup, path, string(out), err)
	}
	return nil
}

func runChownR(userGroup, path string) error {
	if out, err := exec.Command("chown", "-R", userGroup, path).CombinedOutput(); err != nil {
		return fmt.Errorf("chown -R %s %s: %s: %w", userGroup, path, string(out), err)
	}
	return nil
}
