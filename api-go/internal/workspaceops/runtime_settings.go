package workspaceops

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"xmustard/api-go/internal/rustcore"
)

type RuntimeModel struct {
	Runtime string `json:"runtime"`
	ID      string `json:"id"`
}

type RuntimeCapabilities struct {
	Runtime    string         `json:"runtime"`
	Available  bool           `json:"available"`
	BinaryPath *string        `json:"binary_path,omitempty"`
	Models     []RuntimeModel `json:"models"`
	Notes      *string        `json:"notes,omitempty"`
}

type AppSettings struct {
	LocalAgentType string  `json:"local_agent_type"`
	CodexBin       *string `json:"codex_bin,omitempty"`
	OpencodeBin    *string `json:"opencode_bin,omitempty"`
	CodexArgs      *string `json:"codex_args,omitempty"`
	CodexModel     *string `json:"codex_model,omitempty"`
	OpencodeModel  *string `json:"opencode_model,omitempty"`
	PostgresDSN    *string `json:"postgres_dsn,omitempty"`
	PostgresSchema string  `json:"postgres_schema"`

	RequireMultiAgentVerification *bool `json:"require_multi_agent_verification,omitempty"`
	ContextVerificationThreshold  int   `json:"context_verification_threshold,omitempty"`
	// PrincipalDistinctness is the verifier distinctness policy (D-16): "token" (the
	// default) or "owner".
	PrincipalDistinctness string `json:"principal_distinctness,omitempty"`
	// TrustedRunKeyPrincipals mirrors the internal setting: the principals that may assert
	// a run or session scope key. Unset trusts nobody (WS-29b).
	TrustedRunKeyPrincipals []string `json:"trusted_run_key_principals,omitempty"`
	// RecallEchoDiscount opts a data dir into the echo-proof recall discount (WS-N7).
	// Omitted means off, so the ranking is unchanged until the retrieval gate clears it.
	RecallEchoDiscount *bool `json:"recall_echo_discount,omitempty"`
}

type LocalAgentCapabilities struct {
	SelectedRuntime       string                `json:"selected_runtime"`
	SupportsLiveSubscribe bool                  `json:"supports_live_subscribe"`
	SupportsTerminal      bool                  `json:"supports_terminal"`
	Runtimes              []RuntimeCapabilities `json:"runtimes"`
}

type RuntimeProbeResult struct {
	Runtime        string  `json:"runtime"`
	Model          string  `json:"model"`
	OK             bool    `json:"ok"`
	Available      bool    `json:"available"`
	CheckedAt      string  `json:"checked_at"`
	DurationMS     int     `json:"duration_ms"`
	ExitCode       *int    `json:"exit_code,omitempty"`
	BinaryPath     *string `json:"binary_path,omitempty"`
	CommandPreview *string `json:"command_preview,omitempty"`
	OutputExcerpt  *string `json:"output_excerpt,omitempty"`
	Error          *string `json:"error,omitempty"`
}

type RunRequest struct {
	Runtime           string  `json:"runtime"`
	Model             string  `json:"model"`
	Instruction       *string `json:"instruction"`
	RunbookID         *string `json:"runbook_id"`
	EvalScenarioID    *string `json:"eval_scenario_id"`
	EvalReplayBatchID *string `json:"eval_replay_batch_id"`
	Planning          bool    `json:"planning"`
	// Caller is the principal that started the run. The HTTP layer sets it from
	// the authenticated token, and it is never decoded from a client: it scopes
	// the shared context prepended to the prompt, so a run carries only memory
	// its starter could recall. Empty (a direct call with no principal) is open
	// mode, which sees workspace-visible memory only.
	Caller string `json:"-"`
}

type AgentQueryRequest struct {
	Runtime string `json:"runtime"`
	Model   string `json:"model"`
	Prompt  string `json:"prompt"`
	// Caller is the starting principal, set by the HTTP layer (see RunRequest).
	Caller string `json:"-"`
}

type RuntimeProbeRequest struct {
	Runtime string `json:"runtime"`
	Model   string `json:"model"`
}

const runtimeGuidanceLimit = 6

func GetSettings(dataDir string) (*AppSettings, error) {
	settings, err := loadSettings(dataDir)
	if err != nil {
		return nil, err
	}
	return &AppSettings{
		LocalAgentType: settings.LocalAgentType,
		CodexBin:       settings.CodexBin,
		OpencodeBin:    settings.OpencodeBin,
		CodexArgs:      settings.CodexArgs,
		CodexModel:     settings.CodexModel,
		OpencodeModel:  settings.OpencodeModel,
		PostgresDSN:    settings.PostgresDSN,
		PostgresSchema: settings.PostgresSchema,

		RequireMultiAgentVerification: settings.RequireMultiAgentVerification,
		ContextVerificationThreshold:  settings.ContextVerificationThreshold,
		PrincipalDistinctness:         settings.PrincipalDistinctness,
		TrustedRunKeyPrincipals:       settings.TrustedRunKeyPrincipals,
		RecallEchoDiscount:            settings.RecallEchoDiscount,
	}, nil
}

func UpdateSettings(dataDir string, settings AppSettings) (*AppSettings, error) {
	distinct := strings.ToLower(strings.TrimSpace(settings.PrincipalDistinctness))
	if distinct != "" && distinct != DistinctToken && distinct != DistinctOwner {
		return nil, fmt.Errorf("principal_distinctness %q is not token or owner: %w", settings.PrincipalDistinctness, ErrInvalidInput)
	}
	runKeys := cleanRunKeyPrincipals(settings.TrustedRunKeyPrincipals)
	if settings.CodexArgs != nil {
		// refused at save time as well as at run time: an admin sees the bad flag now
		if _, err := sanitizeCodexArgs(*settings.CodexArgs); err != nil {
			return nil, err
		}
	}
	next := appSettings{
		LocalAgentType: fallbackString(strings.TrimSpace(settings.LocalAgentType), "codex"),
		CodexBin:       trimOptional(settings.CodexBin),
		OpencodeBin:    trimOptional(settings.OpencodeBin),
		CodexArgs:      trimOptional(settings.CodexArgs),
		CodexModel:     trimOptional(settings.CodexModel),
		OpencodeModel:  trimOptional(settings.OpencodeModel),
		PostgresDSN:    trimOptional(settings.PostgresDSN),
		PostgresSchema: fallbackString(strings.TrimSpace(settings.PostgresSchema), "xmustard"),

		RequireMultiAgentVerification: settings.RequireMultiAgentVerification,
		ContextVerificationThreshold:  settings.ContextVerificationThreshold,
		PrincipalDistinctness:         distinct,
		TrustedRunKeyPrincipals:       runKeys,
		RecallEchoDiscount:            settings.RecallEchoDiscount,
	}
	if err := writeJSON(filepath.Join(dataDir, "settings.json"), next); err != nil {
		return nil, err
	}
	return GetSettings(dataDir)
}

// DetectRuntimes lists agent runtimes with LIVE model detection (bounded child
// processes) and refreshes the cached model list that scans report.
func DetectRuntimes(dataDir string) ([]RuntimeCapabilities, error) {
	return detectRuntimes(dataDir, true)
}

// DetectRuntimesCached lists agent runtimes without launching any agent CLI: binary
// availability comes from settings/PATH and model lists from the last live detection.
// Workspace scans use it so loading a repository never starts an external agent.
func DetectRuntimesCached(dataDir string) ([]RuntimeCapabilities, error) {
	return detectRuntimes(dataDir, false)
}

type runtimeModelsCache struct {
	OpencodeBinary string   `json:"opencode_binary"`
	OpencodeModels []string `json:"opencode_models"`
	DetectedAt     string   `json:"detected_at"`
}

func runtimeModelsCachePath(dataDir string) string {
	return filepath.Join(dataDir, "runtime_models_cache.json")
}

func detectRuntimes(dataDir string, live bool) ([]RuntimeCapabilities, error) {
	settings, err := loadSettings(dataDir)
	if err != nil {
		return nil, err
	}
	codexBin := resolveBinary(settings.CodexBin, "codex")
	opencodeBin := resolveBinary(settings.OpencodeBin, "opencode")
	codexModels := make([]RuntimeModel, 0, len(defaultCodexModels))
	for _, model := range defaultCodexModels {
		codexModels = append(codexModels, RuntimeModel{Runtime: "codex", ID: model})
	}
	opencodeModels := []RuntimeModel{}
	if opencodeBin != "" {
		var ids []string
		if live {
			ids = detectOpencodeModels(opencodeBin)
			_ = writeJSON(runtimeModelsCachePath(dataDir), runtimeModelsCache{OpencodeBinary: opencodeBin, OpencodeModels: ids, DetectedAt: nowUTC()})
		} else {
			var cache runtimeModelsCache
			if readJSON(runtimeModelsCachePath(dataDir), &cache) == nil && cache.OpencodeBinary == opencodeBin {
				ids = cache.OpencodeModels
			}
		}
		for _, model := range ids {
			opencodeModels = append(opencodeModels, RuntimeModel{Runtime: "opencode", ID: model})
		}
	}
	return []RuntimeCapabilities{
		{
			Runtime:    "codex",
			Available:  codexBin != "",
			BinaryPath: optionalString(codexBin),
			Models:     codexModels,
			Notes:      optionalString("Uses codex exec JSON streaming for issue runs."),
		},
		{
			Runtime:    "opencode",
			Available:  opencodeBin != "",
			BinaryPath: optionalString(opencodeBin),
			Models:     opencodeModels,
			Notes:      optionalString("Uses opencode run JSON streaming and supports local OpenCode providers."),
		},
	}, nil
}

func GetLocalAgentCapabilities(dataDir string) (*LocalAgentCapabilities, error) {
	settings, err := loadSettings(dataDir)
	if err != nil {
		return nil, err
	}
	runtimes, err := DetectRuntimes(dataDir)
	if err != nil {
		return nil, err
	}
	return &LocalAgentCapabilities{
		SelectedRuntime:       settings.LocalAgentType,
		SupportsLiveSubscribe: settings.LocalAgentType == "codex",
		SupportsTerminal:      true,
		Runtimes:              runtimes,
	}, nil
}

func ProbeRuntime(dataDir string, workspaceID string, runtime string, model string) (*RuntimeProbeResult, error) {
	snapshot, err := loadSnapshot(dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	if err := validateRuntimeModel(dataDir, runtime, model); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "runtime") {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	command, err := buildRuntimeCommand(
		dataDir,
		runtime,
		model,
		snapshot.Workspace.RootPath,
		"Reply with JSON only: "+`{"status":"ok","runtime":"`+runtime+`","model":"`+model+`"}`,
	)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	execution := runManagedCommandWithFallback(snapshot.Workspace.RootPath, 45*time.Second, command)
	durationMS := int(time.Since(started).Milliseconds())
	commandPreview := shellPreview(command)
	runtimes, _ := DetectRuntimes(dataDir)
	var runtimeEntry *RuntimeCapabilities
	for idx := range runtimes {
		if runtimes[idx].Runtime == runtime {
			runtimeEntry = &runtimes[idx]
			break
		}
	}
	result := &RuntimeProbeResult{
		Runtime:        runtime,
		Model:          model,
		Available:      runtimeEntry != nil && runtimeEntry.Available,
		CheckedAt:      nowUTC(),
		DurationMS:     durationMS,
		CommandPreview: &commandPreview,
	}
	if runtimeEntry != nil {
		result.BinaryPath = runtimeEntry.BinaryPath
	}
	result.ExitCode = execution.ExitCode
	combinedOutput := execution.Output
	summary := summarizeRunOutput(runtime, combinedOutput)
	excerpt := summaryString(summary, "text_excerpt")
	if strings.TrimSpace(excerpt) == "" {
		excerpt = fallbackCommandSummary("Runtime probe", execution, 0)
	}
	result.OutputExcerpt = optionalExcerpt(excerpt)
	if execution.TimedOut {
		result.OK = false
		result.Error = optionalString("Probe timed out after 45 seconds")
		return result, nil
	}
	result.OK = execution.Err == nil
	if execution.Err != nil {
		errText := excerpt
		if strings.TrimSpace(errText) == "" {
			errText = fallbackCommandSummary("Runtime probe", execution, 0)
		}
		result.Error = &errText
	}
	if execution.Err == nil && result.ExitCode == nil {
		exitCode := 0
		result.ExitCode = &exitCode
	}
	return result, nil
}

func StartIssueRun(dataDir string, workspaceID string, issueID string, request RunRequest) (*runRecord, error) {
	packet, scenario, err := buildIssueWorkPacketForRun(dataDir, workspaceID, issueID, request)
	if err != nil {
		return nil, err
	}
	if err := validateRuntimeModel(dataDir, request.Runtime, request.Model); err != nil {
		return nil, err
	}
	prompt := packet.Prompt
	if request.Instruction != nil && strings.TrimSpace(*request.Instruction) != "" {
		prompt = prompt + "\n\nAdditional operator instruction:\n" + strings.TrimSpace(*request.Instruction)
	}
	prompt = applyActiveContextToPrompt(dataDir, workspaceID, prompt, request.Caller)
	command, err := buildRuntimeCommand(dataDir, request.Runtime, request.Model, packet.Workspace.RootPath, prompt)
	if err != nil {
		return nil, err
	}
	runID := "run_" + hashID(workspaceID, issueID, nowUTC())[:12]
	run := &runRecord{
		RunID:             runID,
		WorkspaceID:       workspaceID,
		IssueID:           issueID,
		Runtime:           request.Runtime,
		Model:             request.Model,
		Status:            map[bool]string{true: "planning", false: "queued"}[request.Planning],
		Title:             request.Runtime + ":" + issueID,
		Prompt:            prompt,
		Command:           command,
		CommandPreview:    shellPreview(command),
		LogPath:           filepath.Join(dataDir, "workspaces", workspaceID, "runs", runID+".log"),
		OutputPath:        filepath.Join(dataDir, "workspaces", workspaceID, "runs", runID+".out.json"),
		CreatedAt:         nowUTC(),
		RunbookID:         trimOptional(request.RunbookID),
		EvalScenarioID:    trimOptional(request.EvalScenarioID),
		EvalReplayBatchID: trimOptional(request.EvalReplayBatchID),
		Worktree:          packet.Worktree,
		GuidancePaths:     guidancePaths(packet.Guidance),
	}
	if err := saveRunRecord(dataDir, *run); err != nil {
		return nil, err
	}
	if scenario != nil {
		if err := recordEvalScenarioRun(dataDir, workspaceID, *scenario, runID); err != nil {
			return nil, err
		}
	}
	if !request.Planning {
		startManagedRun(dataDir, *run, packet.Workspace.RootPath)
	}
	action := map[bool]string{true: "run.planning", false: "run.queued"}[request.Planning]
	evalSuffix := ""
	if request.EvalScenarioID != nil && strings.TrimSpace(*request.EvalScenarioID) != "" {
		evalSuffix = " via eval scenario " + strings.TrimSpace(*request.EvalScenarioID)
	}
	batchSuffix := ""
	if request.EvalReplayBatchID != nil && strings.TrimSpace(*request.EvalReplayBatchID) != "" {
		batchSuffix = " in replay batch " + strings.TrimSpace(*request.EvalReplayBatchID)
	}
	summary := map[bool]string{
		true:  fmt.Sprintf("Started %s run with planning for %s%s%s", request.Runtime, issueID, evalSuffix, batchSuffix),
		false: fmt.Sprintf("Queued %s run for %s%s%s", request.Runtime, issueID, evalSuffix, batchSuffix),
	}[request.Planning]
	if err := appendRunActivityWithActor(
		dataDir,
		workspaceID,
		issueID,
		runID,
		action,
		summary,
		activityActor{
			Kind:    "agent",
			Name:    request.Runtime,
			Runtime: ptr(request.Runtime),
			Model:   ptr(request.Model),
			Key:     "agent:" + request.Runtime + ":" + request.Model,
			Label:   request.Runtime + ":" + request.Model,
		},
		map[string]any{"runtime": request.Runtime, "model": request.Model, "runbook_id": request.RunbookID, "planning": request.Planning, "eval_scenario_id": request.EvalScenarioID, "eval_replay_batch_id": request.EvalReplayBatchID},
	); err != nil {
		return nil, err
	}
	return run, nil
}

func buildIssueWorkPacketForRun(
	dataDir string,
	workspaceID string,
	issueID string,
	request RunRequest,
) (*IssueContextPacket, *EvalScenarioRecord, error) {
	if request.EvalScenarioID == nil || strings.TrimSpace(*request.EvalScenarioID) == "" {
		packet, err := BuildIssueWorkPacket(dataDir, workspaceID, issueID, firstNonEmptyPtr(request.RunbookID))
		return packet, nil, err
	}
	scenarioID := strings.TrimSpace(*request.EvalScenarioID)
	scenarios, err := loadEvalScenarios(dataDir, workspaceID)
	if err != nil {
		return nil, nil, err
	}
	var scenario *EvalScenarioRecord
	for idx := range scenarios {
		if scenarios[idx].ScenarioID == scenarioID {
			scenario = &scenarios[idx]
			break
		}
	}
	if scenario == nil {
		return nil, nil, os.ErrNotExist
	}
	if scenario.IssueID != issueID {
		return nil, nil, Invalid(fmt.Sprintf("eval scenario %s does not belong to issue %s", scenarioID, issueID))
	}
	packet, err := BuildIssueContextPacket(dataDir, workspaceID, issueID)
	if err != nil {
		return nil, nil, err
	}
	packet = applyEvalScenarioToPacket(packet, *scenario)
	if runbookID := firstNonEmptyPtr(request.RunbookID); runbookID != "" {
		runbook, err := resolveRunbook(dataDir, workspaceID, runbookID)
		if err != nil {
			return nil, nil, err
		}
		packet.Runbook = renderRunbookSteps(runbook.Template)
		packet.Prompt = packet.Prompt + "\n\nSelected runbook: " + runbook.Name + "\n" + strings.TrimSpace(runbook.Template)
	}
	return packet, scenario, nil
}

func applyEvalScenarioToPacket(packet *IssueContextPacket, scenario EvalScenarioRecord) *IssueContextPacket {
	guidance := packet.Guidance
	if len(scenario.GuidancePaths) > 0 {
		lookup := map[string]RepoGuidanceRecord{}
		for _, item := range packet.Guidance {
			lookup[item.Path] = item
		}
		guidance = []RepoGuidanceRecord{}
		for _, path := range scenario.GuidancePaths {
			if item, ok := lookup[path]; ok {
				guidance = append(guidance, item)
			}
		}
	}
	verificationProfiles := packet.AvailableVerificationProfiles
	if len(scenario.VerificationProfileIDs) > 0 {
		lookup := map[string]rustcore.VerificationProfileInput{}
		for _, item := range packet.AvailableVerificationProfiles {
			lookup[item.ProfileID] = item
		}
		verificationProfiles = []rustcore.VerificationProfileInput{}
		for _, profileID := range scenario.VerificationProfileIDs {
			if item, ok := lookup[profileID]; ok {
				verificationProfiles = append(verificationProfiles, item)
			}
		}
	}
	ticketContexts := packet.TicketContexts
	if len(scenario.TicketContextIDs) > 0 {
		lookup := map[string]TicketContextRecord{}
		for _, item := range packet.TicketContexts {
			lookup[item.ContextID] = item
		}
		ticketContexts = []TicketContextRecord{}
		for _, contextID := range scenario.TicketContextIDs {
			if item, ok := lookup[contextID]; ok {
				ticketContexts = append(ticketContexts, item)
			}
		}
	}
	browserDumps := packet.BrowserDumps
	if len(scenario.BrowserDumpIDs) > 0 {
		lookup := map[string]BrowserDumpRecord{}
		for _, item := range packet.BrowserDumps {
			lookup[item.DumpID] = item
		}
		browserDumps = []BrowserDumpRecord{}
		for _, dumpID := range scenario.BrowserDumpIDs {
			if item, ok := lookup[dumpID]; ok {
				browserDumps = append(browserDumps, item)
			}
		}
	}
	summaryLines := []string{
		"Evaluation scenario: " + scenario.Name,
		"Scenario id: " + scenario.ScenarioID,
	}
	if scenario.Description != nil && strings.TrimSpace(*scenario.Description) != "" {
		summaryLines = append(summaryLines, "Description: "+strings.TrimSpace(*scenario.Description))
	}
	if scenario.Notes != nil && strings.TrimSpace(*scenario.Notes) != "" {
		summaryLines = append(summaryLines, "Notes: "+strings.TrimSpace(*scenario.Notes))
	}
	if len(scenario.GuidancePaths) > 0 {
		summaryLines = append(summaryLines, "Pinned guidance: "+strings.Join(scenario.GuidancePaths, ", "))
	}
	if len(scenario.TicketContextIDs) > 0 {
		summaryLines = append(summaryLines, "Pinned ticket context: "+strings.Join(scenario.TicketContextIDs, ", "))
	}
	if len(scenario.VerificationProfileIDs) > 0 {
		summaryLines = append(summaryLines, "Pinned verification profiles: "+strings.Join(scenario.VerificationProfileIDs, ", "))
	}
	if len(scenario.BrowserDumpIDs) > 0 {
		summaryLines = append(summaryLines, "Pinned browser dumps: "+strings.Join(scenario.BrowserDumpIDs, ", "))
	}
	packet.Guidance = guidance
	packet.AvailableVerificationProfiles = verificationProfiles
	packet.TicketContexts = ticketContexts
	packet.BrowserDumps = browserDumps
	packet.RetrievalLedger = buildContextRetrievalLedger(
		packet.Issue,
		packet.TreeFocus,
		packet.EvidenceBundle,
		packet.RelatedPaths,
		guidance,
		packet.DynamicContext,
		packet.MatchedPathInstructions,
	)
	packet.Prompt = strings.Join(summaryLines, "\n") + "\n\n" + buildIssueContextPrompt(
		packet.Workspace,
		packet.Issue,
		packet.TreeFocus,
		packet.RecentFixes,
		packet.RecentActivity,
		guidance,
		verificationProfiles,
		ticketContexts,
		packet.ThreatModels,
		browserDumps,
		packet.VulnerabilityFindings,
		packet.RelatedPaths,
		packet.RepoMap,
		packet.DynamicContext,
		packet.SemanticStatus,
		packet.RetrievalLedger,
		packet.RepoConfig,
		packet.MatchedPathInstructions,
	)
	return packet
}

func recordEvalScenarioRun(dataDir string, workspaceID string, scenario EvalScenarioRecord, runID string) error {
	if slices.Contains(scenario.RunIDs, runID) {
		return nil
	}
	scenarios, err := loadEvalScenarios(dataDir, workspaceID)
	if err != nil {
		return err
	}
	updated := scenario
	updated.RunIDs = append(append([]string{}, scenario.RunIDs...), runID)
	updated.UpdatedAt = nowUTC()
	next := make([]EvalScenarioRecord, 0, len(scenarios))
	for _, item := range scenarios {
		if item.ScenarioID == scenario.ScenarioID {
			next = append(next, updated)
			continue
		}
		next = append(next, item)
	}
	if err := saveEvalScenarios(dataDir, workspaceID, next); err != nil {
		return err
	}
	return appendIssueActivity(
		dataDir,
		workspaceID,
		scenario.IssueID,
		runID,
		"eval_scenario.executed",
		"Queued fresh run for eval scenario "+scenario.Name,
		map[string]any{"scenario_id": scenario.ScenarioID, "run_id": runID},
	)
}

func StartAgentQuery(dataDir string, workspaceID string, request AgentQueryRequest) (*runRecord, error) {
	snapshot, err := loadSnapshot(dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	trimmedPrompt := strings.TrimSpace(request.Prompt)
	if trimmedPrompt == "" {
		return nil, Invalid("prompt is required")
	}
	// A "provider:<name>" or "route" runtime executes the query by calling a model
	// directly instead of shelling out to a CLI runtime.
	if provider, ok := isProviderRuntime(request.Runtime); ok {
		return StartProviderRunForCaller(dataDir, workspaceID, provider, request.Model, trimmedPrompt, request.Caller)
	}
	guidance, err := ListWorkspaceGuidanceRecords(dataDir, workspaceID)
	if err != nil {
		return nil, err
	}
	if len(guidance) > runtimeGuidanceLimit {
		guidance = guidance[:runtimeGuidanceLimit]
	}
	if err := validateRuntimeModel(dataDir, request.Runtime, request.Model); err != nil {
		return nil, err
	}
	prompt := applyActiveContextToPrompt(dataDir, workspaceID, applyGuidanceToPrompt(trimmedPrompt, guidance), request.Caller)
	command, err := buildRuntimeCommand(dataDir, request.Runtime, request.Model, snapshot.Workspace.RootPath, prompt)
	if err != nil {
		return nil, err
	}
	runID := "run_" + hashID(workspaceID, "workspace-query", nowUTC())[:12]
	worktree := readWorktreeStatus(snapshot.Workspace.RootPath)
	run := &runRecord{
		RunID:          runID,
		WorkspaceID:    workspaceID,
		IssueID:        "workspace-query",
		Runtime:        request.Runtime,
		Model:          request.Model,
		Status:         "queued",
		Title:          request.Runtime + ":workspace-query",
		Prompt:         prompt,
		Command:        command,
		CommandPreview: shellPreview(command),
		LogPath:        filepath.Join(dataDir, "workspaces", workspaceID, "runs", runID+".log"),
		OutputPath:     filepath.Join(dataDir, "workspaces", workspaceID, "runs", runID+".out.json"),
		CreatedAt:      nowUTC(),
		Worktree:       worktree,
		GuidancePaths:  guidancePathList(guidance),
	}
	if err := saveRunRecord(dataDir, *run); err != nil {
		return nil, err
	}
	startManagedRun(dataDir, *run, snapshot.Workspace.RootPath)
	if err := appendRunActivityWithActor(
		dataDir,
		workspaceID,
		run.IssueID,
		runID,
		"run.query",
		fmt.Sprintf("Queued %s workspace query", request.Runtime),
		activityActor{
			Kind:    "agent",
			Name:    request.Runtime,
			Runtime: ptr(request.Runtime),
			Model:   ptr(request.Model),
			Key:     "agent:" + request.Runtime + ":" + request.Model,
			Label:   request.Runtime + ":" + request.Model,
		},
		map[string]any{"runtime": request.Runtime, "model": request.Model, "prompt_preview": trimmedPrompt[:min(len(trimmedPrompt), 160)]},
	); err != nil {
		return nil, err
	}
	return run, nil
}

func applyGuidanceToPrompt(prompt string, guidance []RepoGuidanceRecord) string {
	if len(guidance) == 0 {
		return prompt
	}
	lines := []string{}
	for _, item := range guidance[:min(len(guidance), runtimeGuidanceLimit)] {
		lines = append(lines, "- "+item.Path+": "+fallbackString(item.Summary, item.Title))
	}
	return "Repository guidance to respect:\n" + strings.Join(lines, "\n") + "\n\n" + prompt
}

const activeContextLimit = 12

// applyActiveContextToPrompt prepends the workspace's promoted shared context —
// entries promoted by context governance, with open-mode self-asserted ones tagged
// as such — to an agent prompt, so every run grounds on the same trusted facts instead of each
// agent re-deriving them. The listing goes through the READER-scoped view (WS-29b):
// caller is the principal that started the run, so the prompt carries only memory
// that principal could recall by itself. A caller with no principal ("" — open
// mode, or a direct call from a non-HTTP path) is read as the open-mode identity,
// which every scope rule refuses, so only workspace-visible memory is included and
// no other principal's private memory can leak into a run. Best-effort and bounded:
// returns the prompt unchanged on error or when nothing has been promoted, and caps
// both entry count and length.
func applyActiveContextToPrompt(dataDir, workspaceID, prompt, caller string) string {
	reader := strings.TrimSpace(caller)
	if reader == "" {
		reader = OpenModeIdentity // the fail-closed reader: workspace scope only
	}
	entries, err := ListContextEntries(dataDir, workspaceID, "promoted", reader)
	if err != nil || len(entries) == 0 {
		return prompt
	}
	if len(entries) > activeContextLimit {
		entries = entries[:activeContextLimit]
	}
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		title := fallbackString(strings.TrimSpace(e.Title), e.ID)
		content := strings.TrimSpace(e.Content)
		if len(content) > 280 {
			content = content[:280] + "…"
		}
		if e.VerificationMode == VerificationSelfAssertedOpen {
			title += " (self-asserted in open mode, not peer-verified)"
		}
		lines = append(lines, "- "+title+": "+content)
	}
	return "Verified shared context (governance-approved):\n" + strings.Join(lines, "\n") + "\n\n" + prompt
}

func guidancePathList(guidance []RepoGuidanceRecord) []string {
	items := make([]string, 0, len(guidance))
	for _, item := range guidance {
		items = append(items, item.Path)
	}
	return items
}

func optionalExcerpt(value string) *string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	if len(trimmed) > 1400 {
		trimmed = strings.TrimSpace(trimmed[:1400]) + "..."
	}
	return &trimmed
}

func summaryString(summary map[string]any, key string) string {
	value, ok := summary[key]
	if !ok {
		return ""
	}
	text, ok := value.(string)
	if !ok {
		return ""
	}
	return text
}
