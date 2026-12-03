package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/CCH-HQ/cchp-cli/internal/contract"
	"github.com/CCH-HQ/cchp-cli/internal/runner"
)

const maxCreateExternalURLBytes = 2048

type createInput struct {
	Kind      string `json:"kind"`
	Role      string `json:"role,omitempty"`
	FileField string `json:"fileField,omitempty"`
	TaskID    string `json:"taskId,omitempty"`
	FileID    string `json:"fileId,omitempty"`
	URL       string `json:"url,omitempty"`
	MediaKind string `json:"mediaKind,omitempty"`
}

type createRequest struct {
	SessionID  string         `json:"sessionId,omitempty"`
	FollowFrom string         `json:"followFromTurnId,omitempty"`
	Model      string         `json:"model"`
	Key        string         `json:"key"`
	Prompt     string         `json:"prompt"`
	Params     map[string]any `json:"params,omitempty"`
	Inputs     []createInput  `json:"inputs,omitempty"`
}

func (a *app) addCreateWorkflows(group *cobra.Command) {
	group.AddCommand(a.generateCommand(), a.retryCreateCommand(), a.waitCreateCommand(), a.createTokenCommand())
	for name, id := range map[string]string{"task": "getTask", "task-file": "downloadTaskFile"} {
		op, _ := a.cat.Get(id)
		cmd := a.opCommand(op, name, false)
		cmd.Aliases = nil
		group.AddCommand(cmd)
	}
}

func (a *app) createCall(ctx context.Context, id string, opts runner.Options) (*contract.Result, error) {
	op, err := a.lookup(id)
	if err != nil {
		return nil, err
	}
	if a.debug {
		a.runner.Debug = a.io.Err
	}
	opts.Op, opts.Agent, opts.AllowWrite, opts.Timeout, opts.DryRun = op, a.agent, a.allowWrite, a.timeout, a.dryRun
	opts.Confirm = a.confirm
	return a.runner.Run(ctx, opts)
}

func (a *app) selectCreateModel(ctx context.Context, key, model, mediaType string) (string, error) {
	res, err := a.createCall(ctx, "listCreateModels", runner.Options{Params: map[string][]string{"key": {key}}})
	if err != nil {
		return "", err
	}
	var models struct {
		Items []struct {
			ID, Type  string
			Available bool
		}
	}
	if err := json.Unmarshal(res.Data, &models); err != nil {
		return "", err
	}
	for _, m := range models.Items {
		if m.Available && (model == "" || m.ID == model) && (mediaType == "" || m.Type == mediaType) {
			return m.ID, nil
		}
	}
	return "", fmt.Errorf("no matching available Create model; check cchp create models --key %s", key)
}

func (a *app) createTokenCommand() *cobra.Command {
	var model, secretPath string
	cmd := &cobra.Command{Use: "token --model MODEL --secret-out FILE", Short: "Issue a 15-minute gateway token for one Create model", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		if model == "" || secretPath == "" {
			return fmt.Errorf("give --model and --secret-out")
		}
		ctx := cmd.Context()
		op, err := a.lookup("createLLMToken")
		if err != nil {
			return err
		}
		confirmed := false
		if !a.dryRun {
			if _, err = a.selectCreateModel(ctx, "default", model, ""); err != nil {
				return err
			}
			if !a.agent && a.confirm != op.ID {
				confirmed, err = a.humanConfirm(op)
				if err != nil || !confirmed {
					return err
				}
			}
		}
		body, err := json.Marshal(map[string]any{
			"name": "create-cli", "allowedModels": []string{model},
			"expiresAt":           time.Now().UTC().Add(15 * time.Minute).Format(time.RFC3339),
			"browserLoginEnabled": false,
		})
		if err != nil {
			return err
		}
		opts := runner.Options{Body: body, SecretOut: secretPath, HumanConfirmed: confirmed}
		res, err := a.createCall(ctx, op.ID, opts)
		if err != nil {
			return err
		}
		return a.emit(op, res)
	}}
	cmd.Flags().StringVar(&model, "model", "", "Allow only this available Create model.")
	cmd.Flags().StringVar(&secretPath, "secret-out", "", "Save the token to a new mode-600 file.")
	return cmd
}

func validateCreateLocalFile(filePath string) error {
	if strings.TrimSpace(filePath) == "" {
		return fmt.Errorf("--reference path cannot be empty")
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return fmt.Errorf("--reference %s: %w", filePath, err)
	}
	if info.IsDir() {
		return fmt.Errorf("--reference %s: path is a directory", filePath)
	}
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("--reference %s: %w", filePath, err)
	}
	return f.Close()
}

func validateCreateReferenceURL(flagName, raw string) error {
	if raw == "" {
		return fmt.Errorf("--%s cannot be empty", flagName)
	}
	if len(raw) > maxCreateExternalURLBytes {
		return fmt.Errorf("--%s must be at most %d bytes", flagName, maxCreateExternalURLBytes)
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f {
			return fmt.Errorf("--%s must not contain whitespace or control characters", flagName)
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("--%s is not a valid URL: %w", flagName, err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("--%s must use https://", flagName)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("--%s must include a host", flagName)
	}
	if u.User != nil {
		return fmt.Errorf("--%s must not contain userinfo", flagName)
	}
	return nil
}

func inferURLMediaKind(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".mp4", ".mov", ".webm", ".m4v":
		return "video"
	default:
		return ""
	}
}

func parseCreateResultRef(raw string) (string, string, error) {
	taskID, fileID, ok := strings.Cut(raw, ":")
	if !ok || taskID == "" || fileID == "" || strings.Contains(fileID, ":") {
		return "", "", fmt.Errorf("--result takes TASK_ID:FILE_ID, got %q", raw)
	}
	return taskID, fileID, nil
}

func (a *app) generateCommand() *cobra.Command {
	var request createRequest
	var mediaType, params, idem string
	var references, referenceURLs, referenceVideoURLs, results []string
	var wait bool
	cmd := &cobra.Command{Use: "generate PROMPT", Short: "Generate an image or video in Create", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		request.Prompt = strings.TrimSpace(args[0])
		if request.Prompt == "" {
			return fmt.Errorf("give a non-empty prompt")
		}
		if mediaType != "image" && mediaType != "video" {
			return fmt.Errorf("--type must be image or video")
		}
		if err := json.Unmarshal([]byte(params), &request.Params); err != nil || request.Params == nil {
			return fmt.Errorf("--params requires a JSON object")
		}
		for _, file := range references {
			if err := validateCreateLocalFile(file); err != nil {
				return err
			}
		}
		for _, raw := range referenceURLs {
			if err := validateCreateReferenceURL("reference-url", raw); err != nil {
				return err
			}
		}
		for _, raw := range referenceVideoURLs {
			if err := validateCreateReferenceURL("reference-video-url", raw); err != nil {
				return err
			}
		}
		type resultRef struct{ taskID, fileID string }
		parsedResults := make([]resultRef, 0, len(results))
		for _, raw := range results {
			tid, fid, err := parseCreateResultRef(raw)
			if err != nil {
				return err
			}
			parsedResults = append(parsedResults, resultRef{taskID: tid, fileID: fid})
		}
		if a.dryRun && request.Model == "" {
			return fmt.Errorf("offline dry runs require --model")
		}
		if request.Model == "" {
			model, err := a.selectCreateModel(ctx, request.Key, "", mediaType)
			if err != nil {
				return err
			}
			request.Model = model
		}
		var formFiles map[string]string
		if len(references) > 0 {
			formFiles = make(map[string]string, len(references))
			for i, file := range references {
				field := fmt.Sprintf("file_%d", i)
				formFiles[field] = file
				request.Inputs = append(request.Inputs, createInput{Kind: "upload", FileField: field})
			}
		}
		for _, raw := range referenceURLs {
			request.Inputs = append(request.Inputs, createInput{
				Kind:      "url",
				URL:       raw,
				MediaKind: inferURLMediaKind(raw),
			})
		}
		for _, raw := range referenceVideoURLs {
			request.Inputs = append(request.Inputs, createInput{
				Kind:      "url",
				URL:       raw,
				MediaKind: "video",
			})
		}
		for _, rr := range parsedResults {
			request.Inputs = append(request.Inputs, createInput{
				Kind:   "result",
				TaskID: rr.taskID,
				FileID: rr.fileID,
			})
		}
		return a.submitCreate(ctx, request, formFiles, idem, wait)
	}}
	f := cmd.Flags()
	f.StringVar(&request.Model, "model", "", "Model ID (default: first available recommendation).")
	f.StringVar(&mediaType, "type", "image", "Type of model to recommend: image or video.")
	f.StringVar(&request.SessionID, "session", "", "Append to this Create session.")
	f.StringVar(&request.Key, "key", "default", "Create key selector: default or your key ID.")
	f.StringVar(&params, "params", "{}", `Model options as JSON, e.g. {"aspectRatio":"16:9","count":1}. See create models.`)
	f.StringArrayVar(&references, "reference", nil, "Local reference image file sent directly with the request (repeatable).")
	f.StringArrayVar(&referenceURLs, "reference-url", nil, "External HTTPS reference image or video URL (repeatable).")
	f.StringArrayVar(&referenceVideoURLs, "reference-video-url", nil, "External HTTPS reference video URL (repeatable; sets mediaKind=video).")
	f.StringArrayVar(&results, "result", nil, "Previously generated result to reuse, as TASK_ID:FILE_ID (repeatable).")
	f.StringVar(&idem, "idempotency-key", "", "Stable submission key. Replays must send identical inputs and files.")
	f.BoolVar(&wait, "wait", false, "Wait for the submitted turn to finish.")
	return cmd
}

func (a *app) submitCreate(ctx context.Context, req createRequest, formFiles map[string]string, idem string, wait bool) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	opts := runner.Options{Body: body, FormFiles: formFiles}
	if idem != "" {
		opts.Params = map[string][]string{"idempotency-key": {idem}}
	}
	res, err := a.createCall(ctx, "submitCreateTurn", opts)
	if err != nil {
		return err
	}
	if !wait || a.dryRun {
		return a.emit(nil, res)
	}
	var accepted struct {
		Turn struct {
			ID            string
			EstimateP90Ms int64
		}
	}
	if err = json.Unmarshal(res.Data, &accepted); err != nil {
		return err
	}
	if accepted.Turn.ID == "" {
		return fmt.Errorf("submission returned no turn ID")
	}
	fmt.Fprintf(a.io.Err, "Turn %s accepted. Resume with cchp create wait %s\n", accepted.Turn.ID, accepted.Turn.ID)
	if accepted.Turn.EstimateP90Ms > 0 {
		fmt.Fprintf(a.io.Err, "Server P90 duration estimate: %s\n", time.Duration(accepted.Turn.EstimateP90Ms)*time.Millisecond)
	}
	return a.waitCreate(ctx, accepted.Turn.ID, 2*time.Second, 30*time.Minute)
}

func (a *app) retryCreateCommand() *cobra.Command {
	var idem string
	var references []string
	cmd := &cobra.Command{Use: "retry TURN_ID", Short: "Start a new, billable attempt with a failed turn's inputs", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if a.dryRun {
			return fmt.Errorf("retry needs the original turn from the server; preview an explicit request with create submit --dry-run --body-file FILE")
		}
		for _, file := range references {
			if err := validateCreateLocalFile(file); err != nil {
				return err
			}
		}
		ctx := cmd.Context()
		res, err := a.createCall(ctx, "getCreateTurn", runner.Options{Params: map[string][]string{"turn-id": {args[0]}}})
		if err != nil {
			return err
		}
		type turnInputResp struct {
			Kind      string `json:"kind"`
			MediaKind string `json:"mediaKind"`
			Role      string `json:"role"`
			TaskID    string `json:"taskId"`
			FileID    string `json:"fileId"`
			URL       string `json:"url"`
		}
		var turn struct {
			SessionID  string          `json:"sessionId"`
			FollowFrom string          `json:"followFromTurnId"`
			Model      string          `json:"model"`
			Prompt     string          `json:"prompt"`
			Params     map[string]any  `json:"params"`
			Inputs     []turnInputResp `json:"inputs"`
			State      string          `json:"state"`
			KeyMode    string          `json:"keyMode"`
			KeyID      string          `json:"keyId"`
			Error      *struct{ Retryable bool }
		}
		if err = json.Unmarshal(res.Data, &turn); err != nil {
			return err
		}
		if (turn.State != "failed" && turn.State != "interrupted") || (turn.Error != nil && !turn.Error.Retryable) {
			return fmt.Errorf("turn %s cannot be retried (%s)", args[0], turn.State)
		}
		key := "default"
		if turn.KeyMode == "own" {
			key = turn.KeyID
			if key == "" {
				return fmt.Errorf("original key unavailable")
			}
		}
		uploadCount := 0
		for _, in := range turn.Inputs {
			if in.Kind == "upload" {
				uploadCount++
			}
		}
		switch {
		case uploadCount == 0 && len(references) > 0:
			return fmt.Errorf("turn %s had no uploaded reference files to re-attach; use cchp create generate to add new references", args[0])
		case uploadCount > 0 && len(references) == 0:
			return fmt.Errorf("turn %s had %d uploaded reference file(s), which CCHP does not store; re-run with %d --reference FILE flag(s) to re-attach them", args[0], uploadCount, uploadCount)
		case uploadCount > 0 && len(references) != uploadCount:
			return fmt.Errorf("turn %s had %d uploaded reference file(s); pass %d --reference FILE flag(s), got %d", args[0], uploadCount, uploadCount, len(references))
		}
		req := createRequest{
			SessionID:  turn.SessionID,
			FollowFrom: turn.FollowFrom,
			Model:      turn.Model,
			Key:        key,
			Prompt:     turn.Prompt,
			Params:     turn.Params,
		}
		var formFiles map[string]string
		if uploadCount > 0 {
			formFiles = make(map[string]string, uploadCount)
		}
		fileIdx := 0
		for _, in := range turn.Inputs {
			switch in.Kind {
			case "upload":
				field := fmt.Sprintf("file_%d", fileIdx)
				formFiles[field] = references[fileIdx]
				fileIdx++
				req.Inputs = append(req.Inputs, createInput{
					Kind:      "upload",
					Role:      in.Role,
					FileField: field,
				})
			case "result":
				req.Inputs = append(req.Inputs, createInput{
					Kind:   "result",
					Role:   in.Role,
					TaskID: in.TaskID,
					FileID: in.FileID,
				})
			case "url":
				req.Inputs = append(req.Inputs, createInput{
					Kind:      "url",
					Role:      in.Role,
					URL:       in.URL,
					MediaKind: in.MediaKind,
				})
			default:
				return fmt.Errorf("turn %s has unsupported input kind %q", args[0], in.Kind)
			}
		}
		return a.submitCreate(ctx, req, formFiles, idem, false)
	}}
	cmd.Flags().StringArrayVar(&references, "reference", nil, "Local reference image file to re-attach for a failed turn with uploaded inputs (repeatable, in original order).")
	cmd.Flags().StringVar(&idem, "idempotency-key", "", "Stable key for replaying this retry request.")
	return cmd
}

func (a *app) waitCreateCommand() *cobra.Command {
	var poll, limit time.Duration
	cmd := &cobra.Command{Use: "wait TURN_ID", Short: "Poll a Create turn until it finishes", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return a.waitCreate(cmd.Context(), args[0], poll, limit)
	}}
	cmd.Flags().DurationVar(&poll, "poll", 2*time.Second, "Interval between reads.")
	cmd.Flags().DurationVar(&limit, "wait-timeout", 30*time.Minute, "Maximum total wait.")
	return cmd
}

func (a *app) waitCreate(ctx context.Context, id string, poll, limit time.Duration) error {
	if poll <= 0 || limit <= 0 {
		return fmt.Errorf("poll interval and wait timeout must be positive")
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for ctx.Err() == nil {
		res, err := a.createCall(ctx, "getCreateTurn", runner.Options{Params: map[string][]string{"turn-id": {id}}})
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			return err
		}
		if a.dryRun {
			return a.emit(nil, res)
		}
		var turn struct{ State string }
		if err = json.Unmarshal(res.Data, &turn); err != nil {
			return err
		}
		switch turn.State {
		case "succeeded", "partial":
			return a.emit(nil, res)
		case "queued", "dispatching", "running", "saving":
		case "failed", "cancelled", "expired", "interrupted":
			return contract.Fail(contract.KindServer, contract.ExitServer, "turn %s ended as %s", id, turn.State).WithHint("See details with cchp create show %s", id)
		default:
			return fmt.Errorf("unknown state %q for turn %s", turn.State, id)
		}
		select {
		case <-ctx.Done():
		case <-time.After(poll):
		}
	}
	return contract.Fail(contract.KindUnknownOutcome, contract.ExitUnknown, "stopped waiting for turn %s", id).WithHint("Resume with cchp create wait %s", id)
}
