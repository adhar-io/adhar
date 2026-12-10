package gameday

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"adhar-io/adhar/platform/events"
	gd "adhar-io/adhar/platform/gameday"
)

var (
	stepStageIndex int
	stepIndex      int
	stepVerdicts   string
	stepOutDir     string
)

// stepCmd is what each pod of the step library runs (`adhar gameday step
// <name>`). Hidden: it needs a run's environment (ADHAR_GAMEDAY_PLAN, the
// snapshot) and is never typed by a person.
var stepCmd = &cobra.Command{
	Use:       "step <guard|preflight|fault|load|recover|revert|collect>",
	Short:     "Run one game-day step (the step library's pods run this)",
	Hidden:    true,
	Args:      cobra.ExactArgs(1),
	ValidArgs: []string{"guard", "preflight", "fault", "load", "recover", "revert", "collect"},
	RunE:      runStep,
}

func init() {
	stepCmd.Flags().IntVar(&stepStageIndex, "stage-index", -1, "The stage's position in the plan (0-based)")
	stepCmd.Flags().IntVar(&stepIndex, "index", -1, "The fault's or load's position in the stage (0-based)")
	stepCmd.Flags().StringVar(&stepVerdicts, "verdicts", "", "The stage's fault verdicts, comma-separated (recover)")
	stepCmd.Flags().StringVar(&stepOutDir, "out", "/tmp/out", "Where the step writes its output parameters")
}

func runStep(cmd *cobra.Command, args []string) error {
	cmd.SilenceUsage = true
	code, err := stepMain(cmd, args) // its defers (the event flush) have run
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
	}
	if code != gd.ExitOK {
		os.Exit(code)
	}
	return nil
}

func stepMain(cmd *cobra.Command, args []string) (int, error) {
	snap, err := gd.ParseSnapshot(os.Getenv("ADHAR_GAMEDAY_PLAN"))
	if err != nil {
		return gd.ExitError, err
	}
	cl, err := connect()
	if err != nil {
		return gd.ExitError, err
	}
	pub := events.NewFromEnv(os.Getenv("ADHAR_CLUSTER"), "gameday")
	rt := &gd.Runtime{
		Snapshot: snap, Run: os.Getenv("ADHAR_GAMEDAY_RUN"), RunUID: os.Getenv("ADHAR_GAMEDAY_RUN_UID"),
		HomeNS: os.Getenv("ADHAR_GAMEDAY_NAMESPACE"), DryRun: os.Getenv("ADHAR_GAMEDAY_DRY_RUN") == "true",
		Kube: cl.kube, Dyn: cl.dyn, Events: pub, OutDir: stepOutDir,
	}
	if u := firstSet(os.Getenv("ADHAR_GAMEDAY_PROMETHEUS_URL"), gd.DefaultPrometheus); u != "" {
		rt.Prom = gd.PromQuerier{URL: u}
	}
	if rt.Run == "" || rt.HomeNS == "" {
		return gd.ExitError, (fmt.Errorf("ADHAR_GAMEDAY_RUN and ADHAR_GAMEDAY_NAMESPACE are not set; this verb runs inside a game-day workflow"))
	}
	// SIGTERM (a Stop, the activeDeadline) cancels the context: the fault step
	// stops its engine on the way out.
	ctx, cancel := signal.NotifyContext(ctxOf(cmd), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	defer func() {
		c, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		pub.Close(c)
	}()
	switch args[0] {
	case "guard":
		ready := make(chan struct{})
		srv := &http.Server{Addr: ":8080", ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			select {
			case <-ready:
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		})}
		go func() { _ = srv.ListenAndServe() }()
		defer srv.Close()
		err = rt.Guard(ctx, ready)
	case "preflight":
		err = rt.Preflight(ctx)
	case "fault":
		err = rt.Fault(ctx, stepStageIndex, stepIndex)
	case "load":
		err = rt.Load(ctx, stepStageIndex, stepIndex)
	case "recover":
		var verdicts []string
		for _, v := range strings.Split(stepVerdicts, ",") {
			if v = strings.TrimSpace(v); v != "" {
				verdicts = append(verdicts, v)
			}
		}
		err = rt.Recover(ctx, stepStageIndex, verdicts)
	case "revert":
		err = rt.Revert(ctx)
	case "collect":
		err = rt.Collect(ctx)
	default:
		return gd.ExitError, fmt.Errorf("unknown step %q", args[0])
	}
	if err != nil {
		var se *gd.StepError
		if errors.As(err, &se) {
			return se.Code, err
		}
		return gd.ExitError, err
	}
	return gd.ExitOK, nil
}

func firstSet(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
