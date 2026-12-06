/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the file at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package down

import (
	"adhar-io/adhar/cmd/helpers"
	"adhar-io/adhar/globals"
	"adhar-io/adhar/platform/config"
	"adhar-io/adhar/platform/logger"
	pfactory "adhar-io/adhar/platform/providers"
	"adhar-io/adhar/platform/providers/kind"
	"adhar-io/adhar/platform/utils"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// DownCmd represents the down command
var DownCmd = &cobra.Command{
	Use:   "down",
	Short: "Tears down an Adhar environment and cleans up its resources",
	Long: `The 'down' command removes an Adhar environment.

With no flags it tears down the local Kind cluster named '` + globals.DefaultClusterName + `'.

Given a configuration file it tears down the CLOUD cluster that 'adhar up'
created for that environment -- droplets/instances, load balancers, firewall,
VPC and SSH key -- through the same provider that created them.

Then it deals with the cluster's BLOCK VOLUMES, which outlive their instances:
once the instances are gone it deletes every volume tagged with the cluster's
install id, without asking again, and reads each one back until the cloud
confirms it is gone; --verbose lists them (id, size, PVC, created). Anything it
could not delete is listed with the command that removes it. --keep-volumes
keeps them and prints how to delete them later. Re-running the same 'adhar down'
after the cluster is gone finishes the job — except that volumes kept ON
PURPOSE (--keep-volumes, or a "no" at a prompt) are deleted only after a
confirmation typed at a terminal, never by --yes. The same holds
for a cluster adhar never saw deleted: one this machine still records as
running that the provider no longer lists (deleted outside adhar, or a lookup
that missed it). Its volumes are listed but never offered while any of them is
attached, and a lookup that could not be completed stops the teardown instead
of reading as "already gone". Volumes from
clusters created before volumes were tagged are offered only when nothing that
could own them is left, and only after a confirmation typed at a terminal.
AKS deletes the disks of its node resource group together with the cluster,
so on AKS there is no list to confirm and --keep-volumes is refused.
A provided cluster (clusterMode: provided) loses nothing, volumes included;
while one may run in the region, nothing is deleted on evidence alone (no
legacy offer, and --purge-orphaned-volumes is refused).

Pass --file (and --env) whenever the environment is not local. Without them
this command only ever looks at Kind, which on a cloud environment deletes
nothing while still reporting success.

During execution:
- Press Ctrl+C to cancel the operation
- Pass --verbose to see the provider output as it happens

Examples:
  # Tear down the local Kind environment
  adhar down

  # Tear down one cloud environment
  adhar down -f config.yaml --env dev

  # Tear down every environment in the file
  adhar down -f config.yaml

  # Skip the confirmation prompts (legacy volumes still need a terminal)
  adhar down -f config.yaml --env dev --yes

  # Delete the cluster but keep its block volumes (and their data)
  adhar down -f config.yaml --env dev --keep-volumes

  # Also remove unattached pvc-* volumes left in the region
  adhar down -f config.yaml --env dev --purge-orphaned-volumes

  # Show detailed information during tear down
  adhar down --verbose`,
	Run: func(cmd *cobra.Command, args []string) {
		if keepVolumes && purgeVolumes {
			// One says keep the volumes, the other says delete more of them.
			fmt.Fprintln(os.Stderr, "Error: --keep-volumes and --purge-orphaned-volumes contradict each other; pass one of them")
			os.Exit(2)
		}

		// Confirm BEFORE the TUI takes over the terminal: a cloud teardown
		// destroys machines, volumes and load balancers that cost money and
		// cannot be undone, and a full-screen spinner is no place to ask.
		if downConfigFile != "" && !forceDelete {
			// The panel names the resources in the vocabulary of the cloud being
			// torn down. The list used to be DigitalOcean's ("droplets… firewall,
			// VPC") whatever the provider was, so an Azure teardown warned about
			// objects Azure does not have and stayed silent about the ones it does.
			//
			// Where it runs matters as much as what is deleted: the same config can
			// point at different accounts, and "are you sure?" is worth nothing if
			// it does not say sure about WHAT, WHERE and under WHICH NAME. See
			// confirm.go.
			plan := buildTeardownPlan(downConfigFile, downEnv, downClusterName)
			plan.KeepVolumes = keepVolumes
			// Refuse an unloadable config BEFORE asking: the teardown would fail
			// on the same error the moment the operator typed "yes".
			if plan.LoadErr != nil {
				fmt.Fprintln(os.Stderr, helpers.ErrorStyle.Render("✖ Nothing was deleted: "+plan.LoadErr.Error()))
				os.Exit(1)
			}
			fmt.Println(RenderTeardownConfirmation(plan))
			fmt.Printf("\n  Type %s to proceed, anything else cancels: ",
				helpers.HighlightStyle.Render("yes"))
			var confirmation string
			fmt.Scanln(&confirmation)
			if confirmation != "yes" {
				helpers.Println("Teardown cancelled.")
				return
			}
		} else if downConfigFile != "" && downEnv != "" {
			// --force skips the prompt, but a scripted `--env dev --force` should
			// still leave a record that the shared cluster took others with it.
			if shared := buildTeardownPlan(downConfigFile, downEnv, downClusterName).SharedWith; len(shared) > 0 {
				fmt.Fprintln(os.Stderr, helpers.WarningStyle.Render(fmt.Sprintf(
					"⚠ %s shares its cluster with %s (isolation: namespace); deleting the cluster deletes them too.",
					downEnv, strings.Join(shared, ", "))))
			}
		}

		// Without a terminal the Bubble Tea program cannot start at all
		// ("could not open a new TTY"), which made `adhar down` unusable from
		// CI, a script, or any non-interactive shell -- while `adhar up` works
		// fine there. Fall back to plain streamed output instead.
		if !stdoutIsTerminal() {
			runTeardownPlain()
			return
		}

		// Initialize spinner model
		s := spinner.New()

		// Use a more interesting spinner if animations are enabled
		if !noAnimation {
			s.Spinner = spinner.Spinner{
				Frames: []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"},
				FPS:    10,
			}
		} else {
			s.Spinner = spinner.Dot
		}

		s.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("#8b5cf6"))

		// Initialize model. --verbose shows the provider output pane; without it
		// the box carries only the step, status and elapsed time.
		m := downModel{
			spinner:       s,
			startTime:     time.Now(),
			sub:           make(chan tea.Msg),
			showExtraInfo: verboseDown,
		}

		// Bubble Tea is given the REAL stdout explicitly, because captureTeardownLogs
		// replaces os.Stdout a few lines below. Without this the UI would render into
		// its own capture pipe and nothing would appear at all.
		realStdout := os.Stdout
		p := tea.NewProgram(m, tea.WithOutput(realStdout))

		// Take the standard logger off the terminal before the UI draws a single
		// frame: provider progress goes into the detail pane instead of on top
		// of the spinner box. See teardownLogCapture.
		capture := captureTeardownLogs(m.sub)

		// Run the UI
		final, runErr := p.Run()
		capture.Restore()

		if runErr != nil {
			helpers.Println("Error running program:", runErr)
			// The providers may have logged why; without this the reason dies
			// with the UI.
			if out := capture.Contents(); out != "" {
				fmt.Fprint(os.Stderr, out)
			}
			os.Exit(1)
		}

		// With --verbose the full provider log follows the summary, so a
		// teardown can be audited after the fact rather than only watched.
		if verboseDown {
			if out := capture.Contents(); out != "" {
				fmt.Fprintf(os.Stderr, "\nProvider log:\n%s", out)
			}
		}
		code := teardownExitCode(final)
		// The volume step runs once the TUI has given the terminal back: it reports
		// on the terminal, and volumes the confirmation did not cover need a typed
		// answer.
		if m, ok := final.(downModel); ok && !m.quitting {
			if !runVolumeStep(m.outcome.VolumeJobs) && code == 0 {
				code = 1
			}
		}
		if code != 0 {
			os.Exit(code)
		}
	},
}

// teardownExitCode is the process exit status for the interactive teardown.
//
// The UI drew "Failed to tear down the environment" and then the command
// exited 0, because the program's own error was the only thing checked and a
// failed teardown is a normal model state, not a program error. Anything that
// keys off the exit status — a wrapper script, `adhar down && adhar up`, CI
// running under a pseudo-terminal — read a teardown that left billing machines
// behind as a success. The plain (non-terminal) path already exits 1; this
// gives the interactive one the same answer. Interrupting with Ctrl+C leaves
// the teardown unfinished too, so it is not a success either (130, the shell's
// convention for SIGINT).
func teardownExitCode(final tea.Model) int {
	m, ok := final.(downModel)
	if !ok {
		return 0
	}
	switch {
	case m.err != nil:
		return 1
	case m.quitting:
		return 130
	}
	return 0
}

var (
	// Platform flags for down command
	forceDelete     bool
	purgeImageCache bool
	verboseDown     bool
	noAnimation     bool
	downConfigFile  string
	downClusterName string
	downEnv         string
	purgeVolumes    bool
	keepVolumes     bool
)

func init() {
	// NOTE: -f is --file here, matching `adhar up` and `adhar cluster delete`.
	// It used to be the shorthand for --force, which meant `adhar down -f
	// config.yaml` force-deleted the local Kind cluster and ignored the file
	// entirely -- the exact command someone reaches for to tear down a cloud
	// environment. --force keeps its long form only.
	DownCmd.Flags().StringVarP(&downConfigFile, "file", "f", "", "Configuration file describing the environment to tear down")
	// Must match whatever `adhar up --name` used. Teardown also searches the legacy
	// environment-name scheme, so a cluster from before the rename is still found.
	DownCmd.Flags().StringVar(&downClusterName, "name", "", "◈ Name of the cluster to tear down (default \""+globals.DefaultClusterName+"\"); must match 'adhar up --name'")
	DownCmd.Flags().StringVar(&downEnv, "env", "", "Environment to tear down (defaults to every environment in --file)")
	DownCmd.Flags().BoolVar(&forceDelete, "force", false, "Skip the confirmation prompt (legacy volumes and volumes kept on purpose still need a terminal)")
	DownCmd.Flags().BoolVarP(&forceDelete, "yes", "y", false, "Same as --force")
	DownCmd.Flags().BoolVar(&keepVolumes, "keep-volumes", false,
		"Keep the cluster's block volumes (and their data) instead of deleting them; prints how to delete them later. "+
			"A later --yes does not delete volumes kept this way. Refused on AKS, which deletes its disks with the cluster")
	DownCmd.Flags().BoolVar(&purgeImageCache, "purge-image-cache", false, "Also remove the local Kind image cache containers and volume (the next `adhar up` pulls everything from the internet again)")
	DownCmd.Flags().BoolVar(&purgeVolumes, "purge-orphaned-volumes", false,
		"Also delete unattached pvc-* block-storage volumes in the cluster's region that carry no other cluster's tag "+
			"and no install id, without listing them first. Only safe when no other Kubernetes cluster uses that region; "+
			"refused when a provided environment in the file may run there.")
	DownCmd.Flags().BoolVarP(&verboseDown, "verbose", "v", false, "Show detailed information during tear down")
	DownCmd.Flags().BoolVar(&noAnimation, "no-animation", false, "Disable animations")
}

// teardownOutcome reports what a teardown ACTUALLY did, so the final screen can
// distinguish "removed" from "found nothing to remove".
//
// Without this the success box said "Cloud resources for production have been
// removed" whenever no error was raised — including the case where no provider
// capable of seeing those resources was configured at all. That is how a
// teardown reported success while an entire GCP cluster kept running
// (2026-09-25); see helpers.NotFoundError.
type teardownOutcome struct {
	// Deleted are environments whose cluster was located and deleted.
	Deleted []string
	// Absent are environments where every configured provider was consulted and
	// none had the cluster. Nothing was deleted, and nothing needed to be.
	Absent []string
	// Preserved are environments whose cluster was PROVIDED (clusterMode:
	// provided). The platform never created them, so it never deletes them; they
	// are reported separately because "nothing was deleted" and "there was
	// nothing to delete" must not look the same on a teardown.
	Preserved []string
	// Searched are the providers that actually answered, across all environments.
	Searched []string
	// PurgedVolumes counts orphaned volumes removed by --purge-orphaned-volumes,
	// including sweeps that ran when no cluster was left to delete.
	PurgedVolumes int
	// VolumeJobs are the clusters whose block volumes the volume step handles
	// once the teardown screen is done: every cluster deleted in this run, and
	// every one that was already gone — its volumes may not be (volumes.go).
	VolumeJobs []volumeJob
}

// downModel is the Bubble Tea model for the down command
type downModel struct {
	spinner       spinner.Model
	step          string
	status        string
	done          bool
	err           error
	quitting      bool
	startTime     time.Time
	elapsedTime   string
	outputLines   []string // accumulated detail lines (shown with --verbose)
	showExtraInfo bool
	sub           chan tea.Msg // teardown goroutine -> UI message stream
	outcome       teardownOutcome
}

// maxDetailLines caps how many detail lines are retained/shown so the pane
// doesn't grow unbounded during teardown.
const maxDetailLines = 200

// Init implements tea.Model
func (m downModel) Init() tea.Cmd {
	return tea.Batch(
		m.spinner.Tick,
		startClusterTeardown(m.sub), // runs the teardown, streaming progress into m.sub
		listenForActivity(m.sub),    // pumps streamed messages into the Update loop
		updateElapsedTime(),
	)
}

// Update implements tea.Model
func (m downModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.String() {
		case "ctrl+c":
			m.quitting = true
			return m, tea.Quit
		}
		return m, nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd

	case logger.StepMsg:
		m.step = string(msg)
		return m, listenForActivity(m.sub)

	case logger.StatusMsg:
		m.status = string(msg)
		return m, listenForActivity(m.sub)

	case logger.ExtraOutputMsg:
		// Append each streamed detail line (splitting on newlines) and cap the
		// retained history so the --verbose pane stays bounded.
		for _, line := range strings.Split(string(msg), "\n") {
			m.outputLines = append(m.outputLines, line)
		}
		if len(m.outputLines) > maxDetailLines {
			m.outputLines = m.outputLines[len(m.outputLines)-maxDetailLines:]
		}
		return m, listenForActivity(m.sub)

	case logger.ErrorMsg:
		m.err = msg.Err
		m.done = true
		return m, tea.Quit

	case teardownOutcome:
		m.outcome = msg
		return m, listenForActivity(m.sub)

	case logger.DoneMsg:
		m.done = true
		return m, tea.Quit

	case logger.ElapsedTimeMsg:
		m.elapsedTime = time.Since(m.startTime).Round(time.Second).String()
		return m, updateElapsedTime()

	default:
		return m, nil
	}
}

// View implements tea.Model
func (m downModel) View() string {
	if m.quitting {
		return helpers.WarningStyle.Render("Operation canceled") + "\nExiting...\n"
	}

	if m.err != nil {
		// Same width and shape as every other frame. A bare multi-line string
		// here is drawn over the previous bordered frame instead of replacing
		// it, which is what produced the torn box mid-sentence.
		body := fmt.Sprintf("%s %s\n\n%s %s",
			helpers.ErrorStyle.Render("✖"),
			helpers.ErrorStyle.Render("Failed to tear down the environment"),
			helpers.InfoStyle.Render("Reason:"),
			wrapText(m.err.Error(), boxTextWidth))

		if hint := teardownHint(m.err); hint != "" {
			body += "\n\n" + helpers.InfoStyle.Render(wrapText(hint, boxTextWidth))
		}

		return fmt.Sprintf("\n%s\n", helpers.BorderStyle.Width(boxWidth).Render(body))
	}

	if m.done {
		target := downEnv
		if target == "" && downConfigFile != "" {
			target = "every environment in " + downConfigFile
		}

		// THREE outcomes, never collapsed into one. "Nothing was found" is not
		// "it has been removed": reporting the second when the first happened is
		// what let a whole GCP cluster survive a teardown that printed a green
		// tick (2026-09-25). See teardownOutcome.
		var successBox string
		switch {
		case downConfigFile != "" && len(m.outcome.Deleted) == 0 && len(m.outcome.Preserved) > 0:
			// A provided cluster was found and deliberately left alone. Reporting
			// this as "nothing was deleted — check your config file" would send the
			// operator looking for a bug that is the mode working as asked.
			successBox = helpers.BorderStyle.Width(boxWidth).Render(
				fmt.Sprintf("%s %s\n\n%s\n\n%s\n",
					helpers.SuccessStyle.Render("✓"),
					helpers.SuccessStyle.Render("Cluster left running"),
					helpers.PanelSubtitleStyle.Render(wrapText(fmt.Sprintf(
						"%s uses clusterMode: provided, so the platform never created the cluster and has not deleted it. "+
							"Nothing in your infrastructure was removed.",
						strings.Join(m.outcome.Preserved, ", ")), boxTextWidth)),
					helpers.InfoStyle.Render(wrapText(
						"To remove the platform from it: kubectl delete adharplatform --all -n "+
							globals.AdharSystemNamespace, boxTextWidth))))

		case downConfigFile != "" && len(m.outcome.Deleted) == 0 && m.outcome.PurgedVolumes > 0:
			// A volume sweep with no cluster left to delete is a real result, not
			// "nothing happened".
			successBox = helpers.BorderStyle.Width(boxWidth).Render(
				fmt.Sprintf("%s %s\n\n%s\n",
					helpers.SuccessStyle.Render("✓"),
					helpers.SuccessStyle.Render("Orphaned storage removed"),
					helpers.PanelSubtitleStyle.Render(wrapText(fmt.Sprintf(
						"%d orphaned volume(s) deleted. No cluster for %s remained to delete.",
						m.outcome.PurgedVolumes, target), boxTextWidth))))

		case downConfigFile != "" && len(m.outcome.Deleted) == 0:
			// Nothing was deleted. Say exactly that, and say where we looked so a
			// wrong config file — the actual cause of that incident — is obvious
			// at a glance rather than after a trip to the cloud console.
			searched := "no provider could be searched"
			if len(m.outcome.Searched) > 0 {
				searched = "searched: " + strings.Join(m.outcome.Searched, ", ")
			}
			body := fmt.Sprintf("%s %s\n\n%s\n\n%s\n",
				helpers.WarningStyle.Render("!"),
				helpers.WarningStyle.Render(absentHeadline(m.outcome)),
				helpers.PanelSubtitleStyle.Render(wrapText(
					"No cluster for "+target+" was found in any provider that "+
						downConfigFile+" configures, so no cluster was removed.", boxTextWidth)),
				helpers.InfoStyle.Render(wrapText(searched+
					". If the environment is running in a cloud, check that this file "+
					"defines that provider — a file that only configures `kind` can "+
					"never see a cloud cluster.", boxTextWidth)))
			successBox = helpers.BorderStyle.Width(boxWidth).Render(body)

		case downConfigFile != "":
			removed := "Cloud resources for " + strings.Join(m.outcome.Deleted, ", ") + " have been removed"
			if m.outcome.PurgedVolumes > 0 {
				removed += fmt.Sprintf(", including %d orphaned volume(s)", m.outcome.PurgedVolumes)
			}
			if len(m.outcome.Preserved) > 0 {
				removed += ". " + strings.Join(m.outcome.Preserved, ", ") +
					" use clusterMode: provided and were left running"
			}
			successBox = helpers.BorderStyle.Width(boxWidth).Render(
				fmt.Sprintf("%s %s\n\n%s\n",
					helpers.SuccessStyle.Render("✓"),
					helpers.SuccessStyle.Render("Successfully tore down Adhar platform!"),
					helpers.PanelSubtitleStyle.Render(wrapText(removed, boxTextWidth))))

		default:
			// Local Kind path: naming "Kind cluster" after a cloud teardown is the
			// kind of wrong detail that sends someone to re-check their account.
			successBox = helpers.BorderStyle.Width(boxWidth).Render(
				fmt.Sprintf("%s %s\n\n%s\n",
					helpers.SuccessStyle.Render("✓"),
					helpers.SuccessStyle.Render("Successfully tore down Adhar platform!"),
					helpers.PanelSubtitleStyle.Render(wrapText("Kind cluster and resources have been removed", boxTextWidth))))
		}

		// Next steps
		nextSteps := fmt.Sprintf(`
%s
  → Run %s to start a new environment
  → Run %s to view the CLI version information
  → Run %s for more commands

  %s %s
`,
			// NOT the panel variant: this block is printed on its own, outside any
			// border, and its own lines are hand-indented two spaces. The heading
			// needs the shared gutter to line up with them.
			helpers.TitleStyle.Render("Next Steps:"),
			helpers.HighlightStyle.Render("adhar up"),
			helpers.HighlightStyle.Render("adhar version"),
			helpers.HighlightStyle.Render("adhar help"),
			helpers.InfoStyle.Render("Teardown completed in:"),
			// Computed here rather than read from the 1-second ticker: a teardown
			// that found nothing finishes in milliseconds, so the first tick never
			// arrived and this printed an empty string.
			helpers.SuccessStyle.Render(time.Since(m.startTime).Round(time.Millisecond).String()))

		return fmt.Sprintf("%s\n%s", successBox, nextSteps)
	}

	// In progress
	status := m.status
	if status == "" {
		status = "Cleaning up..."
	}

	step := m.step
	if step == "" {
		step = "Working"
	}

	// Separated by a middot rather than run together. Concatenating them read as
	// one broken sentence that said the environment twice —
	// "Tearing down dev Locating cluster 'dev'" — because the step already
	// carries the name the status then repeats.
	//
	// Exactly one space each side of the dot. SubtitleStyle carries MarginLeft(2),
	// which it applies to whatever it renders, so padding the separator here as
	// well produced four cells before the dot and two after:
	// "Deleting cluster    ·  Deleting Kind cluster 'adhar'...". The margin is
	// dropped for this fragment and the spacing written out literally, so what is
	// in the string is what lands on the screen.
	// PanelTitleStyle, not TitleStyle: inside the border the gutter is already
	// paid, and TitleStyle's own MarginLeft(2) turned the single space after the
	// spinner into three — "⠼   Tearing down dev" against a plain "Elapsed
	// time:" one cell in.
	// One blank row between the heading and the live block, and none between the
	// spinner and the elapsed time: those two belong together as the thing that
	// is moving, while the heading is standing context.
	view := fmt.Sprintf("\n\n%s %s",
		m.spinner.View(),
		helpers.PanelTitleStyle.Render(step))
	if status != "" {
		view += helpers.PanelSubtitleStyle.Render(" · " + status)
	}

	// One blank line before the elapsed time — not two, which was the original
	// and gave the panel more vertical space than the three lines of content it
	// frames, and not zero, which is what a single "\n" produces: that only ends
	// the spinner's line, so the elapsed time sat directly beneath it with the
	// comment here claiming otherwise.
	timeInfo := fmt.Sprintf("\n\n%s %s",
		helpers.InfoStyle.Render("Elapsed time:"),
		m.elapsedTime)

	// Show streamed command output with --verbose
	var extraInfo string
	if m.showExtraInfo {
		detail := strings.Join(m.outputLines, "\n")
		if strings.TrimSpace(detail) == "" {
			detail = "(waiting for output…)"
		}
		extraInfo = fmt.Sprintf("\n\n%s\n%s",
			helpers.PanelTitleStyle.Render("Command Output:"),
			helpers.BorderStyle.Render(detail))
	}

	// Add a progress indicator
	mainContent := helpers.BorderStyle.Width(boxWidth).Render(
		helpers.PanelTitleStyle.Render("Deleting cloud resources — this can take several minutes") +
			view + timeInfo + extraInfo)

	return fmt.Sprintf("\n%s\n", mainContent)
}

// listenForActivity returns a command that blocks until the teardown goroutine
// emits its next message, then delivers it to the Update loop. The loop re-issues
// this command after each streamed message so progress flows continuously.
func listenForActivity(sub chan tea.Msg) tea.Cmd {
	return func() tea.Msg {
		return <-sub
	}
}

// startClusterTeardown launches the teardown in a background goroutine that
// streams step/status/detail messages onto sub. It returns immediately so the
// UI stays responsive (spinner, elapsed time, and the --verbose output pane).
func startClusterTeardown(sub chan tea.Msg) tea.Cmd {
	return func() tea.Msg {
		go teardown(sub)
		return nil
	}
}

// teardown performs the cluster deletion, emitting progress and detailed command
// output onto sub. The detail lines are what --verbose reveals.
func teardown(sub chan tea.Msg) {
	emit := func(m tea.Msg) { sub <- m }
	detail := func(format string, a ...interface{}) {
		sub <- logger.ExtraOutputMsg(fmt.Sprintf(format, a...))
	}
	// emitCmdOutput streams a command's combined output line-by-line into detail.
	emitCmdOutput := func(out []byte) {
		for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				detail("  %s", line)
			}
		}
	}

	// A configuration file means the environment may live in a cloud, and the
	// Kind path below would silently do nothing there.
	if downConfigFile != "" {
		teardownFromConfig(emit, detail)
		return
	}

	// Step 1: Check if the Kind cluster exists
	emit(logger.StepMsg("Checking cluster"))
	emit(logger.StatusMsg("Docker and Kind"))
	detail("→ Checking Docker daemon and Kind availability")
	exists, err := kindClusterExists()
	if err != nil {
		detail("✖ %v", err)
		emit(logger.ErrorMsg{Err: fmt.Errorf("failed to check if cluster exists: %w", err)})
		return
	}
	if !exists {
		detail("✖ No Kind cluster named '%s' found", globals.DefaultClusterName)
		// Keep this to ONE line: the View renders it inside a fixed-width box,
		// and embedded newlines paint over the frame beneath. The guidance for
		// cloud environments is added by the View, styled, on its own lines.
		emit(logger.ErrorMsg{Err: fmt.Errorf("no local Kind cluster named %q exists", globals.DefaultClusterName)})
		return
	}
	detail("● Found a cluster to tear down")

	// Step 2: Delete the Kind cluster (with timeout)
	emit(logger.StepMsg("Deleting cluster"))
	clusterNames := []string{globals.DefaultClusterName, "adhar-local"}
	deleted := false

	for _, clusterName := range clusterNames {
		emit(logger.StatusMsg(fmt.Sprintf("Kind '%s'", clusterName)))
		detail("→ kind delete cluster --name %s", clusterName)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		deleteCmd := exec.CommandContext(ctx, "kind", "delete", "cluster", "--name", clusterName)
		output, err := deleteCmd.CombinedOutput()
		cancel()
		emitCmdOutput(output)

		if err == nil {
			deleted = true
			detail("● Deleted cluster '%s'", clusterName)
			break
		}
		// Fallback: force-remove the node containers for this cluster.
		// Uses whichever engine hosts the cluster -- Podman and the nerdctl
		// family accept the same subcommands, and hardcoding `docker` here made
		// teardown a no-op on a Podman-only machine.
		eng := utils.DetectContainerEngine()
		detail("! kind delete failed for '%s' (%v) — removing containers directly with %s", clusterName, err, eng.Binary)
		for _, suffix := range []string{"-control-plane", "-worker", "-worker2"} {
			_ = exec.Command(eng.Binary, "rm", "-f", clusterName+suffix).Run()
		}
		detail("  removed any leftover '%s' %s containers", clusterName, eng.Name)
	}

	// Step 3: Clean up the kind network. The image caches sit on it: stop them
	// first (kept, with their cached layers, for the next `adhar up`) or purge
	// them when asked.
	eng := utils.DetectContainerEngine()
	emit(logger.StepMsg("Cleaning up"))
	if purgeImageCache {
		emit(logger.StatusMsg("image cache containers and volume"))
		detail("→ %s rm -f adhar-registry-cache-* && %s volume rm %s", eng.Binary, eng.Binary, kind.RegistryCacheVolume)
	} else {
		emit(logger.StatusMsg("image cache stopped, kept for the next `adhar up` (--purge-image-cache removes it)"))
		detail("→ %s stop adhar-registry-cache-*", eng.Binary)
	}
	kind.StopRegistryCache(context.Background(), purgeImageCache)
	emit(logger.StatusMsg(fmt.Sprintf("the 'kind' %s network", eng.Name)))
	detail("→ %s network rm kind", eng.Binary)
	_ = exec.Command(eng.Binary, "network", "rm", "kind").Run()

	if !deleted {
		// Check if containers were at least removed via the fallback
		out, _ := exec.Command(eng.Binary, "ps", "-a", "--filter", "name=adhar", "--format", "{{.Names}}").CombinedOutput()
		if strings.TrimSpace(string(out)) == "" {
			deleted = true // Containers gone via fallback cleanup
			detail("● No adhar containers remain")
		}
	}

	if !deleted {
		emit(logger.ErrorMsg{Err: fmt.Errorf("failed to delete cluster. Tried: %v", clusterNames)})
		return
	}

	// Step 4: Clean up leftover files
	emit(logger.StatusMsg("Removing leftover kubeconfig files..."))
	removed := cleanupFiles(clusterNames...)
	if len(removed) == 0 {
		detail("→ No leftover kubeconfig files to remove")
	} else {
		for _, f := range removed {
			detail("  removed %s", f)
		}
	}

	emit(logger.StatusMsg("Teardown complete"))
	detail("● Teardown complete")
	emit(logger.DoneMsg{})
}

// cleanupFiles removes any leftover kubeconfig files generated during 'up' and
// returns the paths it removed (for the detailed teardown output).
//
// `clusters` are the clusters that were actually deleted. Their kubeconfig does
// NOT match the glob below: `adhar up` writes it to
// ~/.adhar/clusters/<name>/kubeconfig, so this step reported "No leftover
// kubeconfig files to remove" while leaving a kubeconfig pointing at a
// control-plane IP that no longer exists — which then answers every kubectl
// with a connection timeout and reads like a broken cluster rather than a
// deleted one. Only the named clusters are touched: that tree also holds the
// kubeconfigs of clusters that are still running, so a glob over it would take
// out the ones the operator did not ask to remove.
func cleanupFiles(clusters ...string) []string {
	patterns := []string{"*-kubeconfig.yaml"}
	var removed []string

	remove := func(dir string) {
		for _, pattern := range patterns {
			glob := pattern
			if dir != "" {
				glob = filepath.Join(dir, pattern)
			}
			if files, err := filepath.Glob(glob); err == nil {
				for _, file := range files {
					if os.Remove(file) == nil {
						removed = append(removed, file)
					}
				}
			}
		}
	}

	// Search home directory, then the current directory.
	home, homeErr := os.UserHomeDir()
	if homeErr == nil {
		remove(home)
	}
	remove("")

	// The per-cluster state kubeconfig of each cluster that was deleted. The SSH
	// key beside it is left alone: this step promises kubeconfigs, and the key is
	// what a re-create of the same cluster name reuses.
	if homeErr == nil {
		for _, name := range clusters {
			if name == "" {
				continue
			}
			kc := filepath.Join(home, ".adhar", "clusters", name, "kubeconfig")
			if err := os.Remove(kc); err == nil {
				removed = append(removed, kc)
			}
		}
	}

	return removed
}

// kindClusterExists checks if the Kind cluster exists and verifies that a
// container engine is running.
//
// Kind runs its nodes on Docker, Podman or a nerdctl-family engine, and which
// one is in use is decided by KIND_EXPERIMENTAL_PROVIDER or by what is
// installed. Demanding Docker specifically made this fail on a working
// Podman machine before it ever looked for the cluster.
func kindClusterExists() (bool, error) {
	eng := utils.DetectContainerEngine()
	if !eng.Available {
		return false, fmt.Errorf(
			"no container engine is running: tried %s. Start one (or set KIND_EXPERIMENTAL_PROVIDER) before tearing down a local cluster",
			strings.Join(utils.EngineNames(), ", "))
	}

	// Check if kind executable exists
	_, err := exec.LookPath("kind")
	if err != nil {
		return false, fmt.Errorf("kind command not found in PATH. Please install kind: https://kind.sigs.k8s.io/docs/user/quick-start/#installation")
	}

	cmd := exec.Command("kind", "get", "clusters")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("failed to run 'kind get clusters': %w\nOutput: %s", err, string(output))
	}

	// Check for both possible cluster names (for backward compatibility)
	clusterOutput := string(output)
	if strings.Contains(clusterOutput, globals.DefaultClusterName) || strings.Contains(clusterOutput, "adhar-local") {
		return true, nil
	}

	return false, nil
}

// updateElapsedTime creates a command that updates the elapsed time every second
func updateElapsedTime() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg {
		return logger.ElapsedTimeMsg(t.Format("15:04:05"))
	})
}

// findCluster locates an environment's cluster in the provider the
// environment runs on — and only there (helpers.FindClusterIn: the all-provider
// search used to fall through to local Kind and delete the developer's local
// cluster when a cloud cluster was already gone). Held in a variable only so
// the whole teardown loop can be driven against a fake cloud in a test
// (teardown_fake_cloud_test.go) — the loop is the code that ends in
// DeleteCluster, and source-text checks were the only guard it had.
var findCluster = helpers.FindClusterIn

// teardownFromConfig removes the cluster(s) an environment file describes,
// through the provider that created them.
//
// This is the path `adhar down` never had. It only ever ran
// `kind delete cluster`, so on a DigitalOcean environment it destroyed nothing,
// printed a success banner, and left the droplets, block volumes, load balancer,
// firewall and VPC running and billing.
func teardownFromConfig(emit func(tea.Msg), detail func(string, ...interface{})) {
	emit(logger.StepMsg("Reading configuration"))
	emit(logger.StatusMsg(downConfigFile))

	cfg, err := config.LoadConfig(downConfigFile)
	if err != nil {
		detail("✖ %v", err)
		emit(logger.ErrorMsg{Err: fmt.Errorf("loading %s: %w", downConfigFile, err)})
		return
	}
	// LoadConfig parses the file; it does NOT expand templates into
	// ResolvedEnvironments. Skipping this made every environment look absent
	// ("environment \"dev\" is not defined") on a file that plainly defines it.
	if err := cfg.ResolveEnvironments(); err != nil {
		detail("✖ %v", err)
		emit(logger.ErrorMsg{Err: fmt.Errorf("resolving environments in %s: %w", downConfigFile, err)})
		return
	}

	// Which environments to remove: the named one, or all of them.
	var envNames []string
	switch {
	case downEnv != "":
		if _, ok := cfg.ResolvedEnvironments[downEnv]; !ok {
			emit(logger.ErrorMsg{Err: fmt.Errorf("environment %q is not defined in %s", downEnv, downConfigFile)})
			return
		}
		envNames = []string{downEnv}
	default:
		for name := range cfg.ResolvedEnvironments {
			envNames = append(envNames, name)
		}
		sort.Strings(envNames)
		if len(envNames) == 0 {
			emit(logger.ErrorMsg{Err: fmt.Errorf("no environments defined in %s", downConfigFile)})
			return
		}
		detail("→ No --env given; tearing down every environment in the file: %s", strings.Join(envNames, ", "))
	}

	// --purge-orphaned-volumes deletes every unattached pvc-* volume in the
	// region that no tag claims, without listing them first. A provided
	// cluster's volumes are exactly that: the platform did not create them, so
	// they carry no install id and no tag of ours. Refused up front, before
	// anything is deleted, wherever a provided environment in this file may run.
	if purgeVolumes {
		for _, envName := range envNames {
			env := cfg.ResolvedEnvironments[envName]
			if !pfactory.ClusterLifecycleIsOurs(clusterModeOf(env)) {
				continue // the loop below refuses or skips it on its own
			}
			if neighbours := providedNeighbours(cfg, env.ResolvedProvider, env.ResolvedRegion); len(neighbours) > 0 {
				emit(logger.ErrorMsg{Err: fmt.Errorf(
					"refusing --purge-orphaned-volumes: %s %s a provided cluster (clusterMode: provided) that may run on %s %s, "+
						"and the purge would delete its unattached volumes — nothing was deleted; run without the flag, and "+
						"the cluster's own volumes are still listed and deleted by their install id",
					strings.Join(neighbours, ", "), pluralVerb(len(neighbours), "is", "are"),
					env.ResolvedProvider, env.ResolvedRegion)})
				return
			}
		}
	}

	ctx := context.Background()
	var failures []string
	outcome := teardownOutcome{}
	// The cluster names actually deleted, so the cleanup step can remove their
	// state kubeconfig and nothing else.
	var deletedClusters []string
	seenProvider := map[string]bool{}
	// Cluster IDs already dealt with this run, so a cluster SHARED by several
	// environments is torn down once.
	//
	// Environments default to `isolation: namespace`, which means dev, test and
	// prod live as namespaces on ONE cluster — `adhar up` knows that
	// (partitionEnvironments / sharedClusterEnvironment in cmd/up/production.go)
	// and provisions a single cluster. `adhar down` did not: it looped over every
	// environment name and called DeleteCluster for each, so the same cluster was
	// deleted three times. On a healthy account the 2nd and 3rd attempts hit a
	// cluster that no longer exists, which is the "any lookup error counts as
	// already gone" trap that once let a whole GCP cluster survive a green
	// teardown. Live proof it was happening (Civo, 2026-10-09) — one cluster id,
	// reported three times:
	//
	//	teardown failed for: dev: failed to delete Civo cluster dc72b5ee-…;
	//	prod: failed to delete Civo cluster dc72b5ee-…;
	//	test: failed to delete Civo cluster dc72b5ee-…
	//
	// Keyed on the resolved cluster ID rather than the environment, because that
	// is the thing being deleted and the only identity the environments share.
	handledCluster := map[string]string{}
	// notDeleted are the handled clusters whose deletion did not happen, so an
	// environment sharing one is reported as failed rather than as removed.
	notDeleted := map[string]bool{}
	for _, envName := range envNames {
		env := cfg.ResolvedEnvironments[envName]
		// Every name this environment's cluster could be registered under: the
		// current scheme first, then the legacy environment name, so a cluster built
		// before the rename is still found and deleted rather than left billing.
		candidates := helpers.EnvironmentClusterNames(downClusterName, env)
		clusterName := candidates[0]

		emit(logger.StepMsg(fmt.Sprintf("Tearing down %s", envName)))
		emit(logger.StatusMsg(fmt.Sprintf("locating '%s'", clusterName)))
		detail("→ environment %s: provider=%s cluster candidates=%v", envName, env.ResolvedProvider, candidates)

		// A PROVIDED cluster is never deleted. Checked before the cluster is even
		// located, because the lookup below ends in DeleteCluster and the only
		// reliable way not to delete someone else's cluster is not to go looking
		// for it. `adhar down` on a provided cluster removes nothing: the platform
		// it installed is removed with kubectl, and the cluster keeps running.
		mode, modeErr := environmentClusterMode(env)
		switch {
		case modeErr != nil:
			detail("  ✖ %v", modeErr)
			failures = append(failures, fmt.Sprintf("%s: %v", envName, modeErr))
			continue
		case !pfactory.ClusterLifecycleIsOurs(mode):
			detail("  ● clusterMode: %s — the platform did not create this cluster, so nothing is deleted", mode)
			detail("    remove the platform from it with: kubectl delete adharplatform --all -n %s", globals.AdharSystemNamespace)
			emit(logger.StatusMsg(fmt.Sprintf("'%s' is a provided cluster — left running", envName)))
			outcome.Preserved = append(outcome.Preserved, envName)
			continue
		case keepVolumes && volumesGoWithTheCluster(env, mode):
			// AKS deletes the disks of its node resource group WITH the cluster,
			// so "keep the volumes" cannot be honoured by deleting it. Refused
			// before the cluster is even located: nothing is deleted.
			detail("  ✖ --keep-volumes cannot be honoured on AKS: deleting the cluster deletes its node resource group and every disk in it")
			failures = append(failures, fmt.Sprintf(
				"%s: --keep-volumes cannot be honoured on AKS (clusterMode: managed) — Azure deletes the disks in the "+
					"cluster's node resource group together with the cluster; nothing was deleted. Snapshot or move the "+
					"disks you need first, then run without --keep-volumes", envName))
			continue
		}
		neighbours := providedNeighbours(cfg, env.ResolvedProvider, env.ResolvedRegion)
		// The environment's provider as `adhar up` built it — its region and
		// clusterConfig over the provider block — for the lookup, the delete,
		// the purge and the volume step alike (environmentProviderOptions).
		envOpts := environmentProviderOptions(env)

		// The environment's provider must actually be configured in this file.
		// When it is not, ResolveEnvironments quietly falls back to whichever
		// provider IS configured — so a cloud environment in a kind-only file
		// resolves to `kind`, the cloud is never queried, and the teardown finds
		// nothing. Say so instead of searching for a cloud cluster locally.
		if _, ok := cfg.Providers[env.ResolvedProvider]; !ok {
			detail("  ✖ provider %q is not configured in %s", env.ResolvedProvider, downConfigFile)
			failures = append(failures, fmt.Sprintf(
				"%s: environment resolves to provider %q, which %s does not configure",
				envName, env.ResolvedProvider, downConfigFile))
			continue
		}

		// Try each candidate; the first one a provider actually has wins. When none
		// matched, the cluster is gone only if EVERY candidate's lookup was
		// conclusive. Keeping just the last error read a lookup that failed for
		// "adhar" (a 503, a rate limit) followed by a conclusive "no dev" as
		// "already gone" — and the volume step then listed the RUNNING cluster's
		// volumes by its install id and deleted the detached ones.
		var found *helpers.ResolvedCluster
		var err, inconclusive error
		for _, candidate := range candidates {
			found, err = findCluster(ctx, cfg, env.ResolvedProvider, candidate, envOpts, func(w string) { detail("  ! %s", w) })
			if err == nil {
				if candidate != clusterName {
					detail("  found it under the legacy name %q (clusters created before `adhar up --name`)", candidate)
				}
				clusterName = candidate
				break
			}
			var nf *helpers.NotFoundError
			if inconclusive == nil && !(errors.As(err, &nf) && nf.Conclusive()) {
				inconclusive = err
			}
		}
		if err != nil && inconclusive != nil {
			err = inconclusive
		}
		if err != nil {
			var nf *helpers.NotFoundError
			switch {
			case errors.As(err, &nf) && nf.Conclusive():
				// Every configured provider answered and none had it. Already gone
				// IS a success for a teardown.
				detail("  %v", err)
				for _, prov := range nf.Searched {
					if !seenProvider[prov] {
						seenProvider[prov] = true
						outcome.Searched = append(outcome.Searched, prov)
					}
				}
				outcome.Absent = append(outcome.Absent, envName)
				emit(logger.StatusMsg(fmt.Sprintf("Nothing to remove for '%s'", envName)))

				// The cluster is gone; its volumes may not be — a teardown that
				// kept them, or one from before volumes were tagged. The volume
				// step looks, by the install ids recorded for these names.
				outcome.VolumeJobs = append(outcome.VolumeJobs, volumeJob{
					Env: envName, ProviderName: env.ResolvedProvider, Region: env.ResolvedRegion,
					ClusterNames: candidates, ClusterMode: mode, ProvidedNeighbours: neighbours,
					ProviderOpts: envOpts,
				})

				// The cluster is gone, but its CSI volumes may not be — and they
				// keep billing. Deleting the cluster is what USED to be the only
				// way to reach the purge, which made the warning the teardown
				// prints impossible to act on afterwards. Sweep here too.
				if purgeVolumes {
					n := purgeOrphanedVolumesFor(ctx, cfg, env.ResolvedProvider, envOpts, emit, detail)
					outcome.PurgedVolumes += n
				}
			case errors.As(err, &nf):
				// A provider could not be consulted, so "not found" proves nothing.
				// Treating this as success is exactly how live infrastructure
				// survives a teardown that prints a green tick.
				detail("  ✖ %v", err)
				failures = append(failures, fmt.Sprintf("%s: %v", envName, err))
			default:
				detail("  ✖ %v", err)
				failures = append(failures, fmt.Sprintf("%s: %v", envName, err))
			}
			continue
		}
		if !seenProvider[found.ProviderName] {
			seenProvider[found.ProviderName] = true
			outcome.Searched = append(outcome.Searched, found.ProviderName)
		}

		detail("  found in provider %s (id %s, status %s)", found.ProviderName, found.Cluster.ID, found.Cluster.Status)
		if !found.IsAdharManaged() {
			detail("  ! cluster is not tagged adhar.io/managed-by=adhar; deleting anyway")
		}

		if owner, done := handledCluster[found.Cluster.ID]; done {
			// Shared cluster: already handled for an earlier environment. Say
			// so rather than attempting it again and reporting the same failure
			// (or the same success) once per environment — and never report it
			// removed when that earlier attempt left it standing.
			if notDeleted[found.Cluster.ID] {
				detail("  ✖ cluster %s is shared with environment %s, whose teardown did not delete it", found.Cluster.ID, owner)
				failures = append(failures, fmt.Sprintf("%s: shares cluster %s with %s, which was not deleted", envName, found.Cluster.ID, owner))
				continue
			}
			detail("  ● cluster %s is shared with environment %s and was already torn down", found.Cluster.ID, owner)
			outcome.Deleted = append(outcome.Deleted, envName)
			continue
		}
		handledCluster[found.Cluster.ID] = envName

		// The issued edge certificate outlives the cluster: keep it for the next one.
		saveEdgeCertificateBeforeTeardown(ctx, clusterName, detail)

		// Write down who this cluster is while it can still be asked — its
		// install id (from its adhar-cluster-spec) and a managed cluster's cloud
		// UUID — because its volumes are listed by those only AFTER it is gone,
		// and a crash, a Ctrl+C or another machine in between must not leave
		// them unattributable (identity.go).
		if err := rememberClusterIdentity(ctx, found, env.ResolvedRegion, clusterName, detail); err != nil {
			detail("  ✖ %v", err)
			failures = append(failures, fmt.Sprintf("%s: %v", envName, err))
			notDeleted[found.Cluster.ID] = true
			continue
		}
		if volumesGoWithTheCluster(env, mode) {
			detail("  ● AKS deletes the disks of its node resource group together with the cluster; they are not listed separately")
		}

		emit(logger.StatusMsg(fmt.Sprintf("deleting '%s' on %s", clusterName, found.ProviderName)))
		if err := found.Provider.DeleteCluster(ctx, found.Cluster.ID); err != nil {
			notDeleted[found.Cluster.ID] = true
			detail("  ✖ %v", err)
			// Attach the remedy when the provider's message needs translating.
			// ExplainAccessError was only ever consulted on the `adhar up` path,
			// so teardown printed raw provider errors — and teardown is where the
			// ones that matter most show up, because a failed delete leaves
			// infrastructure billing. A suspended Civo account (2026-10-09) reads
			// as a permissions or quota fault unless something says otherwise.
			if remedy := pfactory.ExplainAccessError(err); remedy != "" {
				detail("  → %s", remedy)
				failures = append(failures, fmt.Sprintf("%s: %v\n    %s", envName, err, remedy))
			} else {
				failures = append(failures, fmt.Sprintf("%s: %v", envName, err))
			}
			continue
		}
		detail("  ● deleted %s", clusterName)
		outcome.Deleted = append(outcome.Deleted, envName)
		deletedClusters = append(deletedClusters, clusterName)
		// Written down at once, before the volume step: a teardown cut short
		// from here on (a crash, a Ctrl+C) must leave records saying the cluster
		// was SEEN deleted, so a re-run finishes its volumes under --yes. A
		// record still marked running is only ever acted on at a terminal
		// (volumes.go, unconfirmedGone).
		if _, err := pfactory.MarkClusterInstallsDeleted(found.ProviderName, env.ResolvedRegion, clusterName,
			"deleted by `adhar down`; its volumes are listed by the volume step"); err != nil {
			detail("  ! could not record that %s was deleted (%v); this run still deals with its volumes", clusterName, err)
		}
		// Its block volumes are the volume step's: listed, confirmed, deleted
		// and verified once this screen is done (volumes.go).
		outcome.VolumeJobs = append(outcome.VolumeJobs, volumeJob{
			Env: envName, ProviderName: found.ProviderName, Region: env.ResolvedRegion,
			ClusterNames: []string{clusterName}, ClusterMode: mode, ProvidedNeighbours: neighbours,
			Provider: found.Provider, ProviderOpts: envOpts, ProviderClusterID: found.Cluster.ID, ClusterDeleted: true,
			DeletedName: clusterName,
		})
	}
	// Reaches the UI before DoneMsg, so the final screen knows whether anything
	// was actually removed.
	emit(outcome)

	emit(logger.StepMsg("Cleaning up"))
	emit(logger.StatusMsg("Removing leftover kubeconfig files..."))
	removed := cleanupFiles(deletedClusters...)
	if len(removed) == 0 {
		detail("→ No leftover kubeconfig files to remove")
	} else {
		for _, f := range removed {
			detail("  removed %s", f)
		}
	}

	if len(failures) > 0 {
		emit(logger.ErrorMsg{Err: fmt.Errorf("teardown failed for: %s", strings.Join(failures, "; "))})
		return
	}

	emit(logger.StatusMsg("Teardown complete"))
	detail("● Teardown complete")
	detail("  Verify with: adhar cluster list --file %s", downConfigFile)
	emit(logger.DoneMsg{})
}

// purgeOrphanedVolumesFor removes leaked CSI volumes through a provider that
// supports doing so without a live cluster.
//
// Providers that do not implement helpers.OrphanVolumeSweeper are reported
// plainly rather than silently skipped: "nothing happened" and "this provider
// cannot do that yet" must not look the same, which is the mistake that let a
// whole cluster survive a teardown in the first place.
func purgeOrphanedVolumesFor(
	ctx context.Context,
	cfg *config.Config,
	providerName string,
	providerOpts map[string]interface{},
	emit func(tea.Msg),
	detail func(string, ...interface{}),
) int {
	emit(logger.StatusMsg(fmt.Sprintf("sweeping orphaned volumes on %s", providerName)))

	p, err := buildTeardownProvider(cfg, providerName, providerOpts)
	if err != nil {
		detail("  ! could not build provider %s to sweep volumes: %v", providerName, err)
		return 0
	}
	sweeper, ok := p.(helpers.OrphanVolumeSweeper)
	if !ok {
		detail("  ! provider %s cannot sweep orphaned volumes without a cluster yet", providerName)
		return 0
	}
	deleted, errs := sweeper.PurgeOrphanedVolumes(ctx)
	for _, e := range errs {
		detail("  ! %s", e)
	}
	switch deleted {
	case 0:
		detail("  → no orphaned volumes to remove in %s", providerName)
	default:
		detail("  ● removed %d orphaned volume(s) in %s", deleted, providerName)
	}
	return deleted
}

// Box geometry. Every frame this command renders uses the same width, so the
// final frame fully replaces the one before it instead of painting over part
// of it.
const (
	boxWidth     = 60
	boxTextWidth = boxWidth - 4 // the border and its padding
)

// teardownHint turns a failure into the next thing to try. It is kept out of
// the error text itself so the error stays one line.
func teardownHint(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no local Kind cluster"):
		return "If this environment runs in a cloud, pass its configuration file: " +
			"adhar down -f <config.yaml> --env <environment>"
	case strings.Contains(msg, "not found in any configured provider"):
		return "Check the environment name and that the configuration file lists the right provider: " +
			"adhar cluster list -f <config.yaml>"
	case strings.Contains(msg, "permission"), strings.Contains(msg, "access"), strings.Contains(msg, "401"):
		return "The provider rejected the credentials. Check the API token in the environment and its scopes."
	default:
		return "Re-run with --verbose to see the provider output."
	}
}

// wrapText breaks s onto lines of at most width runes, on word boundaries, so
// long messages stay inside the box border.
func wrapText(s string, width int) string {
	if width <= 0 {
		return s
	}
	var lines []string
	for _, paragraph := range strings.Split(s, "\n") {
		line := ""
		for _, word := range strings.Fields(paragraph) {
			switch {
			case line == "":
				line = word
			case len(line)+1+len(word) <= width:
				line += " " + word
			default:
				lines = append(lines, line)
				line = word
			}
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// stdoutIsTerminal reports whether the spinner UI can be driven at all.
func stdoutIsTerminal() bool {
	return term.IsTerminal(int(os.Stdout.Fd()))
}

// runTeardownPlain performs the same teardown without the full-screen UI,
// printing each step as a line. This is what CI, scripts and piped output get.
func runTeardownPlain() {
	sub := make(chan tea.Msg)
	go teardown(sub)

	// Same honesty requirement as the interactive final screen: a run that
	// deleted nothing must not sign off with a bare "Teardown complete." This is
	// the path a pipe or CI takes, so it is the one most likely to be trusted
	// without a human reading the detail lines.
	var outcome teardownOutcome
	for msg := range sub {
		switch m := msg.(type) {
		case teardownOutcome:
			outcome = m
		case logger.StepMsg:
			helpers.Printf("\n==> %s\n", string(m))
		case logger.StatusMsg:
			fmt.Printf("    %s\n", string(m))
		case logger.ExtraOutputMsg:
			// Detail lines are the --verbose pane in the UI.
			if verboseDown {
				for _, line := range strings.Split(string(m), "\n") {
					if strings.TrimSpace(line) != "" {
						fmt.Printf("      %s\n", line)
					}
				}
			}
		case logger.ErrorMsg:
			fmt.Fprintf(os.Stderr, "\nError: %v\n", m.Err)
			if hint := teardownHint(m.Err); hint != "" {
				fmt.Fprintf(os.Stderr, "%s\n", hint)
			}
			// Clusters that WERE deleted still leave volumes behind.
			runVolumeStep(outcome.VolumeJobs)
			os.Exit(1)
		case logger.DoneMsg:
			printPlainOutcome(outcome)
			if !runVolumeStep(outcome.VolumeJobs) {
				os.Exit(1)
			}
			return
		}
	}
}

// absentHeadline heads the report of a teardown that found no cluster to
// delete. "Nothing was deleted" is only true when no volume step follows: a
// gone cluster's volumes are still listed — and deleted, when confirmed —
// right after this summary, and a report that says "Nothing was deleted" above
// "Deleted 1 volume(s)" contradicts itself.
func absentHeadline(outcome teardownOutcome) string {
	if len(outcome.VolumeJobs) > 0 {
		return "No cluster was deleted — any block volumes it left are dealt with below"
	}
	return "Nothing was deleted"
}

// printPlainOutcome is the final summary of the plain (non-terminal) path.
func printPlainOutcome(outcome teardownOutcome) {
	if downConfigFile != "" && len(outcome.Deleted) == 0 && len(outcome.Preserved) > 0 {
		helpers.Printf("\nNothing was deleted, and nothing should have been: %s use clusterMode: provided.\n",
			strings.Join(outcome.Preserved, ", "))
		fmt.Printf("  The platform did not create those clusters, so it did not destroy them.\n")
		fmt.Printf("  Remove the platform from a provided cluster with:\n")
		fmt.Printf("    kubectl delete adharplatform --all -n %s\n", globals.AdharSystemNamespace)
		return
	}
	if downConfigFile != "" && len(outcome.Deleted) == 0 {
		target := downEnv
		if target == "" {
			target = "every environment in " + downConfigFile
		}
		searched := "no provider could be searched"
		if len(outcome.Searched) > 0 {
			searched = "searched: " + strings.Join(outcome.Searched, ", ")
		}
		if outcome.PurgedVolumes > 0 {
			// A sweep that removed volumes did real work; do not file it
			// under "nothing was deleted".
			helpers.Printf("\nRemoved %d orphaned volume(s). No cluster for %s remained to delete.\n",
				outcome.PurgedVolumes, target)
			return
		}
		helpers.Printf("\n! %s.\n", absentHeadline(outcome))
		fmt.Printf("  No cluster for %s was found in any provider that %s configures (%s).\n",
			target, downConfigFile, searched)
		fmt.Printf("  If that environment is running in a cloud, check that this file defines\n")
		fmt.Printf("  that provider — a file configuring only `kind` can never see a cloud cluster.\n")
		return
	}
	if len(outcome.Deleted) > 0 {
		msg := "\nTeardown complete — removed: " + strings.Join(outcome.Deleted, ", ")
		if outcome.PurgedVolumes > 0 {
			msg += fmt.Sprintf(" (plus %d orphaned volume(s))", outcome.PurgedVolumes)
		}
		if len(outcome.Preserved) > 0 {
			msg += "; left running (clusterMode: provided): " + strings.Join(outcome.Preserved, ", ")
		}
		helpers.Printf("%s\n", msg)
		return
	}
	helpers.Printf("\nTeardown complete.\n")
	return
}

// teardownLogCapture redirects the standard `log` package away from the
// terminal for as long as the Bubble Tea program owns it, and re-publishes each
// line into the UI's detail pane instead.
//
// Without this the screen is unreadable. Providers log their progress through
// `log.Printf` (the Azure provider alone prints its parsed config, every
// discovered resource and every deleted VM), which writes straight to stderr
// while Bubble Tea is redrawing a bordered spinner box on stdout. The two
// interleave mid-frame, so the box is torn in half, "Elapsed time" lines pile
// up, and half-written log lines appear inside the border — which is exactly
// what a real `adhar down` on Azure looked like.
//
// Nothing is dropped. Every line is kept in `buf` for `--verbose` and for the
// failure path, and delivered to the live pane on a best-effort basis: the send
// is non-blocking because `sub` is unbuffered and consumed by the Update loop,
// so a blocking write from the teardown goroutine could deadlock the very UI it
// is trying to inform.
type teardownLogCapture struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	sub  chan tea.Msg
	prev io.Writer
	flag int

	// os.Stdout is captured too, because the providers report progress with
	// fmt.Printf, not through the log package — provider_cluster.go alone has 93
	// such calls ("Step 1/8: Terminating EC2 instances...", the discovered-resource
	// bullets). Those bypass log.SetOutput entirely and land on the terminal Bubble
	// Tea is redrawing, with two visible results: the spinner box is torn apart
	// mid-frame, and because the TUI leaves the cursor mid-line a bare "\n" moves
	// DOWN but not to column 0 — so each bullet starts where the last ended and the
	// list walks diagonally off the screen.
	prevStdout *os.File
	pipeW      *os.File
	done       chan struct{}
}

func captureTeardownLogs(sub chan tea.Msg) *teardownLogCapture {
	c := &teardownLogCapture{sub: sub, prev: log.Writer(), flag: log.Flags()}
	log.SetOutput(c)

	// Take os.Stdout as well. fmt.Printf resolves os.Stdout at call time, so
	// reassigning the variable redirects every existing call site — all 93 of them
	// — without touching provider code, and catches any added later.
	//
	// Bubble Tea must keep the REAL terminal: it is given it explicitly via
	// tea.WithOutput before this runs, so the UI still draws while provider output
	// is diverted into its detail pane.
	if r, w, err := os.Pipe(); err == nil {
		c.prevStdout, c.pipeW, c.done = os.Stdout, w, make(chan struct{})
		os.Stdout = w
		go func() {
			defer close(c.done)
			sc := bufio.NewScanner(r)
			sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
			for sc.Scan() {
				c.publish(sc.Text())
			}
		}()
	}
	return c
}

// publish records a line and offers it to the detail pane without blocking.
func (c *teardownLogCapture) publish(line string) {
	c.mu.Lock()
	c.buf.WriteString(line + "\n")
	c.mu.Unlock()
	if strings.TrimSpace(line) == "" {
		return
	}
	select {
	case c.sub <- logger.ExtraOutputMsg(line):
	default:
		// The Update loop is busy; the line is in buf and Flush will show it.
	}
}

// Write keeps the line and offers it to the detail pane without ever blocking.
func (c *teardownLogCapture) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		c.publish(line)
	}
	return len(p), nil
}

// Restore puts the standard logger and os.Stdout back the way they were found,
// and waits for the reader to drain so a final line is not lost to the race
// between closing the pipe and the UI exiting.
func (c *teardownLogCapture) Restore() {
	log.SetOutput(c.prev)
	log.SetFlags(c.flag)
	if c.pipeW != nil {
		os.Stdout = c.prevStdout
		_ = c.pipeW.Close()
		<-c.done
		c.pipeW = nil
	}
}

// Contents returns everything the providers logged.
func (c *teardownLogCapture) Contents() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// teardownResourceSummary lists, in the target cloud's own vocabulary, what the
// confirmation is about to destroy.
//
// The prompt used to print one hardcoded list — "instances, block volumes, load
// balancers, firewall, VPC and SSH key" — for every provider. That is
// DigitalOcean's model. On Azure it warned about a firewall and a VPC that do
// not exist while saying nothing about the resource group, the NICs or the
// public IPs that teardown actually removes, so the one screen whose entire job
// is informed consent was describing a different cloud.
//
// Best effort by design: this runs before the teardown and must never be the
// reason a teardown cannot start, so an unreadable or ambiguous config falls
// back to generic wording rather than failing.
func teardownResourceSummary(configFile, envName string) string {
	const generic = "compute instances, disks, load balancers, networking and the cluster SSH key."

	if configFile == "" {
		return generic
	}
	cfg, err := config.LoadConfig(configFile)
	if err != nil {
		return generic
	}
	if err := cfg.ResolveEnvironments(); err != nil {
		return generic
	}

	// Collect the distinct providers in scope: one named environment, or every
	// environment in the file.
	providers := map[string]bool{}
	if envName != "" {
		if env, ok := cfg.ResolvedEnvironments[envName]; ok {
			providers[env.ResolvedProvider] = true
		}
	} else {
		for _, env := range cfg.ResolvedEnvironments {
			providers[env.ResolvedProvider] = true
		}
	}
	if len(providers) != 1 {
		// Nothing to be gained from guessing across a mixed set.
		return generic
	}

	for name := range providers {
		if summary, ok := providerResourceSummaries[name]; ok {
			return summary
		}
	}
	return generic
}

// providerResourceSummaries names what each provider's teardown deletes, using
// the terms that provider's console and docs use — so the line can be checked
// against what the reader sees in their cloud portal.
var providerResourceSummaries = map[string]string{
	globals.CloudProviderAzure: "virtual machines, managed disks, load balancer, NICs, public IPs, " +
		"network security group and virtual network (the resource group itself is kept unless Adhar created it).",
	globals.CloudProviderAWS: "EC2 instances, EBS volumes, load balancers, security groups, subnets, " +
		"internet gateway, VPC and the cluster key pair.",
	globals.CloudProviderGKE: "compute instances, persistent disks, forwarding rules, firewall rules, " +
		"subnetwork and VPC network.",
	globals.CloudProviderDO:   "droplets, block volumes, load balancers, firewall, VPC and SSH key.",
	globals.CloudProviderCivo: "instances, volumes, load balancers, firewall, network and SSH key.",
	globals.CloudProviderKind: "the local Kind cluster and its containers (no cloud resources).",
}

// teardownTargetDescription names WHERE the teardown will act — the provider and
// its region — so the confirmation identifies the blast radius, not just its
// shape.
//
// "Are you sure?" is worth little if it does not say sure about what, where. The
// same configuration file can point at different accounts depending on which
// credentials happen to be in the environment, and this session has already seen
// that go wrong: a teardown was aimed at one AWS account while the operator was
// thinking of another.
//
// Best effort, like teardownResourceSummary: it runs before any deletion and must
// never be the reason a teardown cannot start, so an unreadable config yields ""
// and the prompt simply omits the line.
func teardownTargetDescription(configFile, envName string) string {
	if configFile == "" {
		return ""
	}
	cfg, err := config.LoadConfig(configFile)
	if err != nil {
		return ""
	}
	if err := cfg.ResolveEnvironments(); err != nil {
		return ""
	}

	type target struct{ provider, region string }
	seen := map[target]bool{}
	add := func(env *config.ResolvedEnvironmentConfig) {
		seen[target{provider: env.ResolvedProvider, region: env.ResolvedRegion}] = true
	}
	if envName != "" {
		if env, ok := cfg.ResolvedEnvironments[envName]; ok {
			add(env)
		}
	} else {
		for _, env := range cfg.ResolvedEnvironments {
			add(env)
		}
	}
	if len(seen) == 0 {
		return ""
	}

	parts := make([]string, 0, len(seen))
	for t := range seen {
		switch {
		case t.provider == "":
			continue
		case t.region == "":
			parts = append(parts, t.provider)
		default:
			parts = append(parts, t.provider+" · "+t.region)
		}
	}
	sort.Strings(parts) // stable, so the prompt reads the same way every run
	return strings.Join(parts, ", ")
}

// environmentClusterMode is how a teardown decides whether the cluster is the
// platform's to delete. Separated from the loop so the decision is testable on
// its own: everything after it in that loop ends in DeleteCluster.
//
// An environment with no provider block resolves to the default, compute — the
// mode the platform has always had. Unknown modes are an ERROR rather than a
// default, because the safe-looking default here is the destructive one.
//
// It is the mode `adhar up` used, read the way `adhar up` reads it
// (pfactory.EnvironmentClusterMode): the provider block AND the environment's
// clusterConfig. Reading the block alone missed `clusterMode: provided` set in
// an environment's clusterConfig — a cluster `adhar up` adopted and this
// teardown would then have located and deleted.
func environmentClusterMode(env *config.ResolvedEnvironmentConfig) (string, error) {
	return pfactory.EnvironmentClusterMode(env)
}
