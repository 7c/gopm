package cli

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"text/template"

	"github.com/spf13/cobra"
)

const (
	unitFilePath        = "/etc/systemd/system/gopm.service"
	needrestartConfDir  = "/etc/needrestart/conf.d"
	needrestartConfPath = "/etc/needrestart/conf.d/50-gopm.conf"
)

const needrestartConfContent = `# Installed by gopm — prevent needrestart from restarting gopm.service
# (and all managed processes) when unrelated packages are updated or a
# managed binary is replaced on disk. Restart individual programs with
# "gopm restart <name>", or restart the daemon with "gopm reboot".
$nrconf{override_rc}{qr(^gopm\.service$)} = 0;
`

var unitTemplate = template.Must(template.New("unit").Parse(`[Unit]
Description=GoPM Process Manager
After=network.target

[Service]
Type=simple
User={{.User}}
Environment=HOME={{.Home}}
Environment=GOPM_HOME={{.Home}}/.gopm
ExecStart=/usr/local/bin/gopm --daemon
ExecReload=/usr/local/bin/gopm restart all
KillMode=mixed
Restart=always
RestartSec=5
LimitNOFILE=65536
LimitNPROC=65536

[Install]
WantedBy=multi-user.target
`))

// installNeedrestartOverride writes confPath if confDir exists as a directory.
// Returns (true, nil) if written, (false, nil) if needrestart is not installed.
func installNeedrestartOverride(confDir, confPath string) (bool, error) {
	info, err := os.Stat(confDir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !info.IsDir() {
		return false, nil
	}
	if err := os.WriteFile(confPath, []byte(needrestartConfContent), 0644); err != nil {
		return false, err
	}
	return true, nil
}

// removeNeedrestartOverride removes confPath if present.
func removeNeedrestartOverride(confPath string) error {
	if err := os.Remove(confPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

type unitData struct {
	User string
	Home string
}

var installCmd = &cobra.Command{
	Use:   "install",
	Short: "Install gopm as a systemd service",
	Args:  cobra.NoArgs,
	Run:   runInstall,
}

var uninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Remove gopm systemd service",
	Args:  cobra.NoArgs,
	Run:   runUninstall,
}

var installUser string

func init() {
	installCmd.Flags().StringVar(&installUser, "user", "", "user to run the service as")
}

func runInstall(cmd *cobra.Command, args []string) {
	if os.Getuid() != 0 {
		outputError("this command must be run as root (use sudo)")
	}

	// Resolve the target user.
	username := installUser
	if username == "" {
		username = os.Getenv("SUDO_USER")
	}
	if username == "" {
		u, err := user.Current()
		if err != nil {
			outputError(fmt.Sprintf("cannot determine current user: %v", err))
		}
		username = u.Username
	}

	u, err := user.Lookup(username)
	if err != nil {
		outputError(fmt.Sprintf("cannot look up user %q: %v", username, err))
	}

	data := unitData{
		User: u.Username,
		Home: u.HomeDir,
	}

	// [1/6] Symlink binary to /usr/local/bin/gopm.
	fmt.Println("[1/6] Linking binary to /usr/local/bin/gopm...")
	self, err := os.Executable()
	if err != nil {
		outputError(fmt.Sprintf("cannot find gopm binary: %v", err))
	}
	self, err = filepath.EvalSymlinks(self)
	if err != nil {
		outputError(fmt.Sprintf("cannot resolve binary path: %v", err))
	}
	self, _ = filepath.Abs(self)

	const installPath = "/usr/local/bin/gopm"
	if self == installPath {
		fmt.Println("  binary already at /usr/local/bin/gopm, skipping")
	} else {
		// Remove existing file or symlink before creating a new one.
		os.Remove(installPath)
		if err := os.Symlink(self, installPath); err != nil {
			outputError(fmt.Sprintf("cannot create symlink: %v", err))
		}
		fmt.Printf("  %s → %s\n", installPath, self)
	}

	// [2/6] Write systemd unit file.
	fmt.Println("[2/6] Writing systemd unit file...")
	f, err := os.Create(unitFilePath)
	if err != nil {
		outputError(fmt.Sprintf("cannot create unit file: %v", err))
	}
	if err := unitTemplate.Execute(f, data); err != nil {
		f.Close()
		outputError(fmt.Sprintf("cannot write unit file: %v", err))
	}
	f.Close()

	// [3/6] Configure needrestart override so package updates don't restart gopm.
	fmt.Println("[3/6] Configuring needrestart override...")
	written, err := installNeedrestartOverride(needrestartConfDir, needrestartConfPath)
	if err != nil {
		outputError(fmt.Sprintf("cannot write needrestart override: %v", err))
	}
	if written {
		fmt.Printf("  wrote %s\n", needrestartConfPath)
	} else {
		fmt.Printf("  %s not found, skipping\n", needrestartConfDir)
	}

	// [4/6] Reload systemd daemon.
	fmt.Println("[4/6] Reloading systemd daemon...")
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		outputError(fmt.Sprintf("daemon-reload failed: %v\n%s", err, out))
	}

	// [5/6] Enable the service.
	fmt.Println("[5/6] Enabling gopm service...")
	if out, err := exec.Command("systemctl", "enable", "gopm").CombinedOutput(); err != nil {
		outputError(fmt.Sprintf("enable failed: %v\n%s", err, out))
	}

	// [6/6] Start the service.
	fmt.Println("[6/6] Starting gopm service...")
	alreadyActive := exec.Command("systemctl", "is-active", "--quiet", "gopm").Run() == nil
	if out, err := exec.Command("systemctl", "start", "gopm").CombinedOutput(); err != nil {
		outputError(fmt.Sprintf("start failed: %v\n%s", err, out))
	}

	fmt.Printf("gopm installed and running as systemd service (user: %s)\n", u.Username)
	if alreadyActive {
		fmt.Println("Note: gopm.service was already running; run `gopm reboot` or `systemctl restart gopm` when ready to apply updated unit settings.")
	}
}

func runUninstall(cmd *cobra.Command, args []string) {
	if os.Getuid() != 0 {
		outputError("this command must be run as root (use sudo)")
	}

	// [1/6] Stop the service.
	fmt.Println("[1/6] Stopping gopm service...")
	// Ignore errors — the service may not be running.
	exec.Command("systemctl", "stop", "gopm").CombinedOutput()

	// [2/6] Disable the service.
	fmt.Println("[2/6] Disabling gopm service...")
	exec.Command("systemctl", "disable", "gopm").CombinedOutput()

	// [3/6] Remove unit file.
	fmt.Println("[3/6] Removing unit file...")
	if err := os.Remove(unitFilePath); err != nil && !os.IsNotExist(err) {
		outputError(fmt.Sprintf("cannot remove unit file: %v", err))
	}

	// [4/6] Remove needrestart override if present.
	fmt.Println("[4/6] Removing needrestart override...")
	if err := removeNeedrestartOverride(needrestartConfPath); err != nil {
		outputError(fmt.Sprintf("cannot remove needrestart override: %v", err))
	}

	// [5/6] Reload systemd daemon.
	fmt.Println("[5/6] Reloading systemd daemon...")
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		outputError(fmt.Sprintf("daemon-reload failed: %v\n%s", err, out))
	}

	// [6/6] Remove symlink from /usr/local/bin.
	fmt.Println("[6/6] Removing /usr/local/bin/gopm...")
	if err := os.Remove("/usr/local/bin/gopm"); err != nil && !os.IsNotExist(err) {
		outputError(fmt.Sprintf("cannot remove symlink: %v", err))
	}

	fmt.Println("gopm systemd service removed")
}
