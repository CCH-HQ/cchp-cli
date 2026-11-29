package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/CCH-HQ/cchp-cli/internal/contract"
	"github.com/CCH-HQ/cchp-cli/internal/runner"
)

type createInput struct {
	Kind         string `json:"kind"`
	Role         string `json:"role,omitempty"`
	AttachmentID string `json:"attachmentId,omitempty"`
	TaskID       string `json:"taskId,omitempty"`
	FileID       string `json:"fileId,omitempty"`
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
	var model, path string
	cmd := &cobra.Command{Use: "token --model MODEL --secret-out FILE", Short: "Issue a 15-minute gateway token for one Create model", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		if model == "" || path == "" {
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
		opts := runner.Options{Body: body, SecretOut: path, HumanConfirmed: confirmed}
		res, err := a.createCall(ctx, op.ID, opts)
		if err != nil {
			return err
		}
		return a.emit(op, res)
	}}
	cmd.Flags().StringVar(&model, "model", "", "Allow only this available Create model.")
	cmd.Flags().StringVar(&path, "secret-out", "", "Save the token to a new mode-600 file.")
	return cmd
}

func (a *app) generateCommand() *cobra.Command {
	var request createRequest
	var mediaType, params, idem string
	var references, attachments []string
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
		if a.dryRun && (request.Model == "" || len(references) > 0) {
			return fmt.Errorf("offline dry runs require --model and pre-uploaded --attachment IDs")
		}
		if request.Model == "" {
			model, err := a.selectCreateModel(ctx, request.Key, "", mediaType)
			if err != nil {
				return err
			}
			request.Model = model
		}
		for _, id := range attachments {
			request.Inputs = append(request.Inputs, createInput{Kind: "attachment", AttachmentID: id})
		}
		for _, file := range references {
			res, err := a.createCall(ctx, "uploadCreateAttachment", runner.Options{FormFiles: map[string]string{"file": file}})
			if err != nil {
				return err
			}
			var upload struct{ ID string }
			if err = json.Unmarshal(res.Data, &upload); err != nil {
				return err
			}
			if upload.ID == "" {
				return fmt.Errorf("upload returned no attachment ID")
			}
			request.Inputs = append(request.Inputs, createInput{Kind: "attachment", AttachmentID: upload.ID})
		}
		return a.submitCreate(ctx, request, idem, wait)
	}}
	f := cmd.Flags()
	f.StringVar(&request.Model, "model", "", "Model ID (default: first available recommendation).")
	f.StringVar(&mediaType, "type", "image", "Type of model to recommend: image or video.")
	f.StringVar(&request.SessionID, "session", "", "Append to this Create session.")
	f.StringVar(&request.Key, "key", "default", "Create key selector: default or your key ID.")
	f.StringVar(&params, "params", "{}", `Model options as JSON, e.g. {"aspectRatio":"16:9","count":1}. See create models.`)
	f.StringArrayVar(&references, "reference", nil, "Local reference image or video to upload (repeatable).")
	f.StringArrayVar(&attachments, "attachment", nil, "Previously uploaded attachment ID (repeatable).")
	f.StringVar(&idem, "idempotency-key", "", "Stable submission key. Replays must use identical inputs and attachment IDs.")
	f.BoolVar(&wait, "wait", false, "Wait for the submitted turn to finish.")
	return cmd
}

func (a *app) submitCreate(ctx context.Context, req createRequest, idem string, wait bool) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	opts := runner.Options{Body: body}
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
	cmd := &cobra.Command{Use: "retry TURN_ID", Short: "Start a new, billable attempt with a failed turn's inputs", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if a.dryRun {
			return fmt.Errorf("retry needs the original turn from the server; preview an explicit request with create submit --dry-run --body-file FILE")
		}
		ctx := cmd.Context()
		res, err := a.createCall(ctx, "getCreateTurn", runner.Options{Params: map[string][]string{"turn-id": {args[0]}}})
		if err != nil {
			return err
		}
		var turn struct {
			createRequest
			State, KeyMode, KeyID string
			Error                 *struct{ Retryable bool }
		}
		if err = json.Unmarshal(res.Data, &turn); err != nil {
			return err
		}
		if (turn.State != "failed" && turn.State != "interrupted") || (turn.Error != nil && !turn.Error.Retryable) {
			return fmt.Errorf("turn %s cannot be retried (%s)", args[0], turn.State)
		}
		turn.Key = "default"
		if turn.KeyMode == "own" {
			turn.Key = turn.KeyID
			if turn.Key == "" {
				return fmt.Errorf("original key unavailable")
			}
		}
		return a.submitCreate(ctx, turn.createRequest, idem, false)
	}}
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
