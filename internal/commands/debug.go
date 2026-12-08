package commands

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/mogmog-0110/mitiru-cli/internal/console"
	"github.com/spf13/cobra"
)

func newDebugCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "debug",
		Short: "Build (Debug) and run with engine debug helpers enabled",
		Long: `Build the current project in Debug configuration and launch it with
runtime debug helpers turned on via environment flags.

Equivalent to 'mitiru run' plus:

  - --config Debug forced (overrides project default)
  - MITIRU_DEBUG=1 in the environment
  - MITIRU_INSPECTOR=1 in the environment (engine inspector window
    opt-in for the 巻き戻しウィンドウ (past-frame rewind); ignored by older
    engine builds)

Standard output, standard error, and exit code are forwarded.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDebug()
		},
	}
	cmd.Flags().StringVar(&buildGenerator, "generator", "",
		"explicit CMake generator (e.g. \"Visual Studio 17 2022\", \"NMake Makefiles\"); default is Ninja")
	return cmd
}

func runDebug() error {
	// --release flag の有無に関わらず Debug configuration を強制する。
	buildRelease = false
	buildConfigName = "Debug"

	result, err := runBuild()
	if err != nil {
		return err
	}
	art := result.Artifacts

	console.Verbosef("Running %s %s [debug mode]\n", filepath.Base(art.HostExePath), art.DllRel)

	cmd := exec.Command(art.HostExePath, art.DllRel)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	cmd.Dir = art.DeployDir
	cmd.Env = append(console.ChildEnv(os.Environ()),
		"MITIRU_DEBUG=1",
		"MITIRU_INSPECTOR=1",
	)

	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return fmt.Errorf("%s", hostExitMessage(filepath.Base(art.HostExePath), exitErr.ExitCode()))
		}
		return fmt.Errorf("%s を起動できません (%w)。", filepath.Base(art.HostExePath), err)
	}
	return nil
}
