/*
 * Copyright 2022 The Gremlins Authors
 *
 *    Licensed under the Apache License, Version 2.0 (the "License");
 *    you may not use this file except in compliance with the License.
 *    You may obtain a copy of the License at
 *
 *        http://www.apache.org/licenses/LICENSE-2.0
 *
 *    Unless required by applicable law or agreed to in writing, software
 *    distributed under the License is distributed on an "AS IS" BASIS,
 *    WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *    See the License for the specific language governing permissions and
 *    limitations under the License.
 */

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MakeNowJust/heredoc"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/go-gremlins/gremlins/internal/coverage"
	"github.com/go-gremlins/gremlins/internal/diff"
	"github.com/go-gremlins/gremlins/internal/engine"
	"github.com/go-gremlins/gremlins/internal/engine/workdir"
	"github.com/go-gremlins/gremlins/internal/exclusion"
	"github.com/go-gremlins/gremlins/internal/log"
	"github.com/go-gremlins/gremlins/internal/mutator"
	"github.com/go-gremlins/gremlins/internal/report"

	"github.com/go-gremlins/gremlins/cmd/internal/flags"
	"github.com/go-gremlins/gremlins/internal/configuration"
	"github.com/go-gremlins/gremlins/internal/gomodule"
)

type unleashCmd struct {
	cmd *cobra.Command
}

const (
	commandName = "unleash"

	paramDiff               = "diff"
	paramBuildTags          = "tags"
	paramCoverPackages      = "coverpkg"
	paramDryRun             = "dry-run"
	paramOutputStatuses     = "output-statuses"
	paramOutput             = "output"
	paramIntegrationMode    = "integration"
	paramExcludeFiles       = "exclude-files"
	paramTestCPU            = "test-cpu"
	paramWorkers            = "workers"
	paramTimeoutCoefficient = "timeout-coefficient"
	paramTestSelection      = "test-selection"
	paramSelectionConfirm   = "test-selection-confirm"
	paramSettleLater        = "settle-later"
	paramSettle             = "settle"
	paramExtraMutants       = "extra-mutants"

	// Thresholds.
	paramThresholdEfficacy  = "threshold-efficacy"
	paramThresholdMCoverage = "threshold-mcover"
)

func newUnleashCmd(ctx context.Context) (*unleashCmd, error) {
	cmd := &cobra.Command{
		Use:     fmt.Sprintf("%s [path]", commandName),
		Aliases: []string{"run", "r"},
		Args:    cobra.MaximumNArgs(1),
		Short:   "Unleash the gremlins",
		Long:    longExplainer(),
		RunE:    runUnleash(ctx),
	}

	if err := setFlagsOnCmd(cmd); err != nil {
		return nil, err
	}

	return &unleashCmd{cmd: cmd}, nil
}

func longExplainer() string {
	return heredoc.Doc(`
		Unleashes the gremlins and performs mutation testing on a Go module. It works by
		first gathering the coverage of the test suite and then analysing the source
		code to look for supported mutants.

		Unleash only tests covered mutants, since it doesn't make sense to test mutants 
		that no test case is able to catch.

		In 'dry-run' mode, unleash only performs the analysis of the source code, but it
		doesn't actually perform the test.

		Thresholds are configurable quality gates that make gremlins exit with an error 
		if those values are not met. Efficacy is the percent of KILLED mutants over
		the total KILLED, LIVED and UNCLASSIFIED mutants. Mutant coverage is the percent of total
		KILLED + LIVED mutants, over the total mutants.
	`)
}

func runUnleash(ctx context.Context) func(cmd *cobra.Command, args []string) error {
	return func(_ *cobra.Command, args []string) error {
		log.Infoln("Starting...")
		wd, _ := os.Getwd()
		path := wd
		if len(args) > 0 {
			path = args[0]
		}
		if !filepath.IsAbs(path) { // the module root, and the files below it, named from the root
			path = filepath.Join(wd, path)
		}
		absolute(wd, configuration.UnleashSettleKey, configuration.UnleashSettleLaterKey, configuration.UnleashOutputKey)
		mod, err := gomodule.Init(path)
		if err != nil {
			return fmt.Errorf("not in a Go module: %w", err)
		}

		workDir, err := os.MkdirTemp(os.TempDir(), "gremlins-")
		if err != nil {
			return fmt.Errorf("impossible to create the workdir: %w", err)
		}
		defer cleanUp(workDir)

		wg := &sync.WaitGroup{}
		wg.Add(1)
		cancelled := false
		var results report.Results
		go runWithCancel(ctx, wg, func(c context.Context) {
			results, err = run(c, mod, workDir)
		}, func() {
			cancelled = true
		})
		wg.Wait()
		if err != nil {
			return err
		}
		if cancelled {
			return nil
		}

		return report.Do(results)
	}
}

// absolute makes the relative paths the settings keys hold absolute against the directory wd, where
// gremlins started: the coverage run changes to the module's root before the run writes them, and
// a later run with --settle reads them from its own directory.
func absolute(wd string, keys ...string) {
	for _, key := range keys {
		if p := configuration.Get[string](key); p != "" && !filepath.IsAbs(p) {
			configuration.Set(key, filepath.Join(wd, p))
		}
	}
}

func runWithCancel(ctx context.Context, wg *sync.WaitGroup, runner func(c context.Context), onCancel func()) {
	c, cancel := context.WithCancel(ctx)
	go func() {
		<-ctx.Done()
		log.Infof("\nShutting down gracefully...\n")
		cancel()
		onCancel()
	}()
	runner(c)
	wg.Done()
}

func cleanUp(wd string) {
	if err := os.RemoveAll(wd); err != nil {
		log.Errorf("impossible to remove temporary folder: %s\n\t%s", err, wd)
	}
}

func run(ctx context.Context, mod gomodule.GoModule, workDir string) (report.Results, error) {
	if err := refuseForeign(mod); err != nil {
		return report.Results{}, err
	}
	if path := configuration.Get[string](configuration.UnleashSettleKey); path != "" {
		return settle(ctx, mod, workDir, path)
	}
	opts, err := settleLater(ctx, mod)
	if err != nil {
		return report.Results{}, err
	}
	extras, err := extraMutants(mod)
	if err != nil {
		return report.Results{}, err
	}
	fDiff, err := diff.New(mod.Root)
	if err != nil {
		return report.Results{}, err
	}

	c := coverage.New(workDir, mod)

	exclude, err := exclusion.New()
	if err != nil {
		return report.Results{}, err
	}

	cProfile, err := c.Run()
	if err != nil {
		return report.Results{}, fmt.Errorf("failed to gather coverage: %w", err)
	}

	wdDealer := workdir.NewCachedDealer(workDir, mod.Root)
	defer wdDealer.Clean()

	jDealer := engine.NewExecutorDealer(mod, wdDealer, cProfile.Elapsed, opts...)

	codeData := engine.CodeData{
		Cov:       cProfile.Profile,
		Diff:      fDiff,
		Exclusion: exclude,
	}

	mut := engine.New(mod, codeData, jDealer, engine.WithExtraMutants(extras))
	results := mut.Run(ctx)

	return results, nil
}

// settleLater prepares a run with --settle-later: it removes what an earlier run left at the
// setting's path, and answers the dealer options that record what a later run settles with (the
// toolchain). A run without the setting needs neither.
func settleLater(ctx context.Context, mod gomodule.GoModule) ([]engine.ExecutorDealerOption, error) {
	later := configuration.Get[string](configuration.UnleashSettleLaterKey)
	if later == "" {
		return nil, nil
	}
	if err := engine.RemoveDeferred(later); err != nil {
		return nil, fmt.Errorf("failed to remove the deferred runs of an earlier run: %w", err)
	}
	tc, err := readToolchain(ctx, mod)
	if err != nil {
		return nil, err
	}

	return []engine.ExecutorDealerOption{engine.WithToolchain(tc)}, nil
}

// readToolchain is the toolchain the go command answers in the run's calling directory, where
// the mutants' tests run.
func readToolchain(ctx context.Context, mod gomodule.GoModule) (engine.Toolchain, error) {
	tc, err := engine.ReadToolchain(ctx, filepath.Join(mod.Root, mod.CallingDir))
	if err != nil {
		return engine.Toolchain{}, fmt.Errorf("failed to read the toolchain: %w", err)
	}

	return tc, nil
}

// settleFileMembers are the members of every settle file WriteDeferred writes.
var settleFileMembers = []string{"timeout", "settings", "files", "mutants"}

// refuseForeign refuses a run with --settle-later whose paths name an existing file in the
// directory of the package it runs or below, before the run changes any file there: the run would
// write its report over an --output file, whatever the file holds, and remove a --settle-later
// file that is not a settle file (settleFile). A run without --settle-later checks neither. Which
// file a later --settle leaves out of its check does not rest on this: that is decided by what the
// deferring run recorded.
func refuseForeign(mod gomodule.GoModule) error {
	later := configuration.Get[string](configuration.UnleashSettleLaterKey)
	if later == "" {
		return nil
	}
	pkg := filepath.Join(mod.Root, mod.CallingDir)
	if inPackage(pkg, later) {
		if data, err := os.ReadFile(later); !errors.Is(err, fs.ErrNotExist) && (err != nil || !settleFile(data)) { //nolint:gosec // the path the user names
			return fmt.Errorf("--%s %s names a file of the package that is not a settle file", paramSettleLater, later)
		}
	}
	if output := configuration.Get[string](configuration.UnleashOutputKey); inPackage(pkg, output) {
		if _, err := os.Lstat(output); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("--%s %s names an existing file of the package, which a run with --%s does not write over", paramOutput, output, paramSettleLater)
		}
	}

	return nil
}

// inPackage reports whether the absolute path p names the package directory pkg or a path below it.
func inPackage(pkg, p string) bool {
	rel, err := filepath.Rel(pkg, p)

	return err == nil && filepath.IsLocal(rel)
}

// settleFile reports whether data reads as a settle file: one JSON object that decodes as an
// engine.Deferred with no member a Deferred does not have, and holds settleFileMembers. The
// decoder reads only the first value; json.Unmarshal refuses anything after it. It keeps a file of
// the user's from removal; it does not prove that gremlins wrote data.
func settleFile(data []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var members map[string]json.RawMessage
	if dec.Decode(new(engine.Deferred)) != nil || json.Unmarshal(data, &members) != nil {
		return false
	}

	return !slices.ContainsFunc(settleFileMembers, func(m string) bool { return members[m] == nil })
}

// extraMutants are the mutants the file --extra-mutants names lists, none without the setting.
func extraMutants(mod gomodule.GoModule) ([]mutator.Mutator, error) {
	path := configuration.Get[string](configuration.UnleashExtraMutantsKey)
	if path == "" {
		return nil, nil
	}
	muts, err := engine.ReadExtraMutants(path, mod)
	if err != nil {
		return nil, fmt.Errorf("failed to read the extra mutants: %w", err)
	}

	return muts, nil
}

// settle gives the mutants a run with --settle-later wrote to the file path their verdicts, each
// run alone in a copy of the module in workDir, and logs each verdict.
func settle(ctx context.Context, mod gomodule.GoModule, workDir, path string) (report.Results, error) {
	d, err := engine.ReadDeferred(path)
	if err != nil {
		return report.Results{}, fmt.Errorf("failed to read the deferred runs: %w", err)
	}
	tc, err := readToolchain(ctx, mod)
	if err != nil {
		return report.Results{}, err
	}
	wdDealer := workdir.NewCachedDealer(workDir, mod.Root)
	defer wdDealer.Clean()
	start := time.Now()
	muts, err := engine.NewExecutorDealer(mod, wdDealer, 0, engine.WithToolchain(tc)).Resume(ctx, d)
	if err != nil {
		return report.Results{}, fmt.Errorf("failed to settle the deferred runs: %w", err)
	}
	logger := report.NewLogger()
	for _, m := range muts {
		logger.Mutant(m)
	}

	return report.Results{Mutants: muts, Elapsed: time.Since(start), Module: mod.Name}, nil
}

func setFlagsOnCmd(cmd *cobra.Command) error {
	cmd.Flags().SortFlags = false
	cmd.Flags().SetNormalizeFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
		from := []string{".", "_"}
		to := "-"
		for _, sep := range from {
			name = strings.ReplaceAll(name, sep, to)
		}

		return pflag.NormalizedName(name)
	})

	fls := []*flags.Flag{
		{Name: paramDryRun, CfgKey: configuration.UnleashDryRunKey, Shorthand: "d", DefaultV: false, Usage: "find mutations but do not executes tests"},
		{Name: paramOutputStatuses, CfgKey: configuration.UnleashOutputStatusesKey, Shorthand: "S", DefaultV: "", Usage: "print only statuses from this flag, allowed values - 'lctkvsru'"},
		{Name: paramBuildTags, CfgKey: configuration.UnleashTagsKey, Shorthand: "t", DefaultV: "", Usage: "a comma-separated list of build tags"},
		{Name: paramCoverPackages, CfgKey: configuration.UnleashCoverPkgKey, DefaultV: "", Usage: "a comma-separated list of package patterns"},
		{Name: paramDiff, CfgKey: configuration.UnleashDiffRef, Shorthand: "D", DefaultV: "", Usage: "diff branch or commit"},
		{Name: paramOutput, CfgKey: configuration.UnleashOutputKey, Shorthand: "o", DefaultV: "", Usage: "set the output file for machine readable results"},
		{Name: paramIntegrationMode, CfgKey: configuration.UnleashIntegrationMode, Shorthand: "i", DefaultV: false, Usage: "makes Gremlins run the complete test suite for each mutation"},
		{Name: paramExcludeFiles, CfgKey: configuration.UnleashExcludeFiles, Shorthand: "E", DefaultV: []string{}, Usage: "exclude files from Gremlins run by filepath regexp"},
		{Name: paramThresholdEfficacy, CfgKey: configuration.UnleashThresholdEfficacyKey, DefaultV: float64(0), Usage: "threshold for code-efficacy percent"},
		{Name: paramThresholdMCoverage, CfgKey: configuration.UnleashThresholdMCoverageKey, DefaultV: float64(0), Usage: "threshold for mutant-coverage percent"},
		{Name: paramWorkers, CfgKey: configuration.UnleashWorkersKey, DefaultV: 0, Usage: "the number of workers to use in mutation testing"},
		{Name: paramTestCPU, CfgKey: configuration.UnleashTestCPUKey, DefaultV: 0, Usage: "the number of CPUs to allow each test run to use"},
		{Name: paramTimeoutCoefficient, CfgKey: configuration.UnleashTimeoutCoefficientKey, DefaultV: 0, Usage: "the coefficient by which the timeout is increased"},
		{Name: paramTestSelection, CfgKey: configuration.UnleashTestSelectionKey, DefaultV: false, Usage: "run, for each mutant, only the tests that cover its position (each test's coverage is gathered once per package)"},
		{Name: paramSelectionConfirm, CfgKey: configuration.UnleashSelectionConfirmKey, DefaultV: 5, Usage: "with --test-selection, the percentage of a package's subset kills confirmed with every test, besides its first"},
		{Name: paramSettleLater, CfgKey: configuration.UnleashSettleLaterKey, DefaultV: "", Usage: "write the mutants that must run again alone to this file, for a later run with --settle, and leave them out of this run's results"},
		{Name: paramSettle, CfgKey: configuration.UnleashSettleKey, DefaultV: "", Usage: "run alone, one at a time, only the mutants a run with --settle-later wrote to this file, and report their verdicts"},
		{Name: paramExtraMutants, CfgKey: configuration.UnleashExtraMutantsKey, DefaultV: "", Usage: "also run the mutants this file lists, one per line, file|original|mutated: in the file, named from the package's directory, the only occurrence of original becomes mutated"},
	}

	for _, f := range fls {
		err := flags.Set(cmd, f)
		if err != nil {
			return err
		}
	}

	return setMutantTypeFlags(cmd)
}

func setMutantTypeFlags(cmd *cobra.Command) error {
	for _, mt := range mutator.Types {
		name := mt.String()
		usage := fmt.Sprintf("enable %q mutants", name)
		param := strings.ReplaceAll(name, "_", "-")
		param = strings.ToLower(param)
		confKey := configuration.MutantTypeEnabledKey(mt)

		err := flags.Set(cmd, &flags.Flag{
			Name:     param,
			CfgKey:   confKey,
			DefaultV: configuration.IsDefaultEnabled(mt),
			Usage:    usage,
		})
		if err != nil {
			return err
		}
	}

	return nil
}
