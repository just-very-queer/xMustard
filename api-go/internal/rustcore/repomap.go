package rustcore

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
)

type RepoMapDirectoryRecord struct {
	Path            string `json:"path"`
	FileCount       int    `json:"file_count"`
	SourceFileCount int    `json:"source_file_count"`
	TestFileCount   int    `json:"test_file_count"`
}

type RepoMapFileRecord struct {
	Path      string `json:"path"`
	Role      string `json:"role"`
	SizeBytes *int64 `json:"size_bytes"`
}

type RepoMapSummary struct {
	WorkspaceID    string                   `json:"workspace_id"`
	RootPath       string                   `json:"root_path"`
	TotalFiles     int                      `json:"total_files"`
	SourceFiles    int                      `json:"source_files"`
	TestFiles      int                      `json:"test_files"`
	TopExtensions  map[string]int           `json:"top_extensions"`
	TopDirectories []RepoMapDirectoryRecord `json:"top_directories"`
	KeyFiles       []RepoMapFileRecord      `json:"key_files"`
	GeneratedAt    string                   `json:"generated_at"`
}

type RepoChangeRecord struct {
	Path         string  `json:"path"`
	Status       string  `json:"status"`
	Scope        string  `json:"scope"`
	PreviousPath *string `json:"previous_path,omitempty"`
	Staged       bool    `json:"staged"`
	Unstaged     bool    `json:"unstaged"`
}

type ChangedSymbolRecord struct {
	Path            string   `json:"path"`
	Symbol          string   `json:"symbol"`
	Kind            string   `json:"kind"`
	LineStart       *int     `json:"line_start,omitempty"`
	LineEnd         *int     `json:"line_end,omitempty"`
	EvidenceSource  string   `json:"evidence_source"`
	SemanticStatus  *string  `json:"semantic_status,omitempty"`
	SelectionReason string   `json:"selection_reason"`
	ChangeScopes    []string `json:"change_scopes"`
	ChangeStatuses  []string `json:"change_statuses"`
}

type ImpactPathRecord struct {
	Path             string `json:"path"`
	Reason           string `json:"reason"`
	DerivationSource string `json:"derivation_source"`
	Score            int    `json:"score"`
}

type SemanticImpactReport struct {
	WorkspaceID         string                `json:"workspace_id"`
	ChangedSymbols      []ChangedSymbolRecord `json:"changed_symbols"`
	LikelyAffectedFiles []ImpactPathRecord    `json:"likely_affected_files"`
	LikelyAffectedTests []ImpactPathRecord    `json:"likely_affected_tests"`
	DerivationSource    string                `json:"derivation_source"`
	Warnings            []string              `json:"warnings"`
	GeneratedAt         string                `json:"generated_at"`
}

type PathSymbolRecord struct {
	Path           string  `json:"path"`
	Symbol         string  `json:"symbol"`
	Kind           string  `json:"kind"`
	LineStart      *int    `json:"line_start,omitempty"`
	LineEnd        *int    `json:"line_end,omitempty"`
	EnclosingScope *string `json:"enclosing_scope,omitempty"`
	EvidenceSource string  `json:"evidence_source"`
	Reason         *string `json:"reason,omitempty"`
	Score          int     `json:"score"`
}

type FileSymbolSummaryMaterializationRecord struct {
	WorkspaceID    string         `json:"workspace_id"`
	Path           string         `json:"path"`
	Language       *string        `json:"language,omitempty"`
	ParserLanguage *string        `json:"parser_language,omitempty"`
	SymbolSource   string         `json:"symbol_source"`
	SymbolCount    int            `json:"symbol_count"`
	SummaryJSON    map[string]any `json:"summary_json"`
}

type SymbolMaterializationRecord struct {
	WorkspaceID    string  `json:"workspace_id"`
	Path           string  `json:"path"`
	Symbol         string  `json:"symbol"`
	Kind           string  `json:"kind"`
	Language       *string `json:"language,omitempty"`
	LineStart      *int    `json:"line_start,omitempty"`
	LineEnd        *int    `json:"line_end,omitempty"`
	EnclosingScope *string `json:"enclosing_scope,omitempty"`
	SignatureText  *string `json:"signature_text,omitempty"`
	SymbolText     *string `json:"symbol_text,omitempty"`
}

type PathSymbolsResult struct {
	WorkspaceID     string                                  `json:"workspace_id"`
	Path            string                                  `json:"path"`
	SymbolSource    string                                  `json:"symbol_source"`
	ParserLanguage  *string                                 `json:"parser_language,omitempty"`
	EvidenceSource  string                                  `json:"evidence_source"`
	SelectionReason string                                  `json:"selection_reason"`
	Symbols         []PathSymbolRecord                      `json:"symbols"`
	FileSummaryRow  *FileSymbolSummaryMaterializationRecord `json:"file_summary_row,omitempty"`
	SymbolRows      []SymbolMaterializationRecord           `json:"symbol_rows,omitempty"`
	Warnings        []string                                `json:"warnings"`
	GeneratedAt     string                                  `json:"generated_at"`
	// TotalSymbols counts every extracted symbol; SymbolsTruncated reports that the
	// display limit (or the extraction bound) hid some of them.
	TotalSymbols     int  `json:"total_symbols"`
	SymbolsTruncated bool `json:"symbols_truncated"`
}

type CodeExplainerResult struct {
	WorkspaceID     string   `json:"workspace_id"`
	Path            string   `json:"path"`
	Role            string   `json:"role"`
	LineCount       int      `json:"line_count"`
	ImportCount     int      `json:"import_count"`
	DetectedSymbols []string `json:"detected_symbols"`
	SymbolSource    string   `json:"symbol_source"`
	ParserLanguage  *string  `json:"parser_language,omitempty"`
	EvidenceSource  string   `json:"evidence_source"`
	SelectionReason string   `json:"selection_reason"`
	Summary         string   `json:"summary"`
	Hints           []string `json:"hints"`
	Warnings        []string `json:"warnings"`
	GeneratedAt     string   `json:"generated_at"`
}

func BuildRepoMap(ctx context.Context, workspaceID string, repoRoot string) (*RepoMapSummary, error) {
	stdout, err := runCoreCtx(ctx, "build-repo-map", workspaceID, repoRoot)
	if err != nil {
		return nil, err
	}
	var summary RepoMapSummary
	if err := json.Unmarshal(stdout, &summary); err != nil {
		return nil, fmt.Errorf("decode rust-core repo-map: %w", err)
	}
	return &summary, nil
}

func BuildSemanticImpact(ctx context.Context, workspaceID string, repoRoot string, changes []RepoChangeRecord) (*SemanticImpactReport, error) {
	changesFile, err := os.CreateTemp("", "xmustard-semantic-impact-*.json")
	if err != nil {
		return nil, fmt.Errorf("create semantic impact change file: %w", err)
	}
	changesPath := changesFile.Name()
	defer os.Remove(changesPath)
	if err := json.NewEncoder(changesFile).Encode(changes); err != nil {
		changesFile.Close()
		return nil, fmt.Errorf("write semantic impact changes: %w", err)
	}
	if err := changesFile.Close(); err != nil {
		return nil, fmt.Errorf("close semantic impact changes: %w", err)
	}

	stdout, err := runCoreCtx(ctx, "semantic-impact", workspaceID, repoRoot, changesPath)
	if err != nil {
		return nil, err
	}
	var report SemanticImpactReport
	if err := json.Unmarshal(stdout, &report); err != nil {
		return nil, fmt.Errorf("decode rust-core semantic impact: %w", err)
	}
	return &report, nil
}

func ExtractPathSymbols(ctx context.Context, workspaceID string, repoRoot string, relativePath string) (*PathSymbolsResult, error) {
	stdout, err := runCoreCtx(ctx, "path-symbols", workspaceID, repoRoot, relativePath)
	if err != nil {
		return nil, err
	}
	var result PathSymbolsResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, fmt.Errorf("decode rust-core path symbols: %w", err)
	}
	return &result, nil
}

// RevisionExplain is the answer a `rev=` explain returns: a file's role, line count and
// declaration names read from Git's object database, never the working tree.
type RevisionExplain struct {
	WorkspaceID     string   `json:"workspace_id"`
	Path            string   `json:"path"`
	Rev             string   `json:"rev"`
	Commit          string   `json:"commit"`
	Role            string   `json:"role"`
	LineCount       int      `json:"line_count"`
	ImportCount     int      `json:"import_count"`
	DetectedSymbols []string `json:"detected_symbols"`
	SymbolSource    string   `json:"symbol_source"`
	EvidenceSource  string   `json:"evidence_source"`
	SelectionReason string   `json:"selection_reason"`
	Summary         string   `json:"summary"`
	GeneratedAt     string   `json:"generated_at"`
}

func ExplainPath(ctx context.Context, workspaceID string, repoRoot string, relativePath string) (*CodeExplainerResult, error) {
	stdout, err := runCoreCtx(ctx, "explain-path", workspaceID, repoRoot, relativePath)
	if err != nil {
		return nil, err
	}
	var result CodeExplainerResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, fmt.Errorf("decode rust-core path explainer: %w", err)
	}
	return &result, nil
}

// ExplainPathRevision runs `explain-path --rev=` for the file at a revision.
func ExplainPathRevision(ctx context.Context, workspaceID string, repoRoot string, relativePath string, rev string) (*RevisionExplain, error) {
	stdout, err := runCoreCtx(ctx, "explain-path", "--rev="+rev, workspaceID, repoRoot, relativePath)
	if err != nil {
		return nil, err
	}
	var result RevisionExplain
	if err := json.Unmarshal(stdout, &result); err != nil {
		return nil, fmt.Errorf("decode rust-core revision explainer: %w", err)
	}
	return &result, nil
}
