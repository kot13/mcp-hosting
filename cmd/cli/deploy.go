package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mcp-hosting/internal/platform/bundle"
	"mcp-hosting/internal/platform/model"
)

// parseFlexible allows positional arguments before flags, which is the natural
// form for "hosting deploy ./site.zip --site <id>".
func parseFlexible(flags *flag.FlagSet, args []string) error {
	var flagArgs, positional []string
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if argument == "--" {
			positional = append(positional, args[index+1:]...)
			break
		}
		if !strings.HasPrefix(argument, "-") || argument == "-" {
			positional = append(positional, argument)
			continue
		}
		flagArgs = append(flagArgs, argument)
		name := strings.TrimLeft(argument, "-")
		if strings.Contains(name, "=") {
			continue
		}
		flagValue := flags.Lookup(name)
		if flagValue == nil {
			continue
		}
		if boolean, ok := flagValue.Value.(interface{ IsBoolFlag() bool }); ok && boolean.IsBoolFlag() {
			continue
		}
		if index+1 < len(args) {
			index++
			flagArgs = append(flagArgs, args[index])
		}
	}
	return flags.Parse(append(flagArgs, positional...))
}

// deployClient talks to the management API. Deploy commands are deliberately
// HTTP-based so the CLI cannot bypass validation, quotas or CAS (ADR-0015).
type deployClient struct {
	base   string
	token  string
	client *http.Client
}

func newDeployClient(api, token string) (*deployClient, error) {
	api = strings.TrimSpace(api)
	if api == "" {
		api = "http://127.0.0.1:8080"
	}
	parsed, err := url.Parse(api)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("invalid --api URL %q", api)
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("--token (or HOSTING_API_TOKEN) is required for deploy commands")
	}
	return &deployClient{
		base:   strings.TrimSuffix(api, "/"),
		token:  token,
		client: &http.Client{Timeout: 5 * time.Minute},
	}, nil
}

func (c *deployClient) request(ctx context.Context, method, path string, body any, headers map[string]string) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := c.client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return response.StatusCode, nil, err
	}
	return response.StatusCode, responseBody, nil
}

func (c *deployClient) upload(ctx context.Context, uploadToken string, data []byte) (int, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPut,
		c.base+"/management/v1/uploads/"+uploadToken, bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Content-Type", "application/zip")
	response, err := c.client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return response.StatusCode, body, err
}

// apiError extracts the shared error envelope for human output.
func apiError(body []byte) (code, message string) {
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil && envelope.Error.Code != "" {
		return envelope.Error.Code, envelope.Error.Message
	}
	return "http_error", strings.TrimSpace(string(body))
}

type deploymentView struct {
	ID           string `json:"id"`
	State        string `json:"state"`
	ManifestName string `json:"manifest_name"`
	FileCount    int    `json:"file_count"`
	TotalBytes   int64  `json:"total_bytes"`
	Error        *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Validation *struct {
		Valid    bool                    `json:"valid"`
		Errors   []model.ValidationIssue `json:"errors"`
		Warnings []model.ValidationIssue `json:"warnings"`
	} `json:"validation"`
}

// readBundle accepts a .zip file or a directory (which is zipped locally).
func (e *env) readBundle(input string) ([]byte, func(), error) {
	info, err := os.Stat(input)
	if err != nil {
		return nil, nil, fmt.Errorf("read bundle %s: %w", input, err)
	}
	if !info.IsDir() {
		data, err := os.ReadFile(input)
		return data, func() {}, err
	}

	temp, err := os.CreateTemp("", "website-*.zip")
	if err != nil {
		return nil, nil, err
	}
	writer := zip.NewWriter(temp)
	walkErr := filepath.Walk(input, func(path string, entry os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(input, path)
		if err != nil {
			return err
		}
		header := &zip.FileHeader{Name: filepath.ToSlash(relative), Method: zip.Deflate}
		header.SetMode(0o644)
		target, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		source, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = source.Close() }()
		_, err = io.Copy(target, source)
		return err
	})
	closeErr := writer.Close()
	closeFileErr := temp.Close()
	cleanup := func() { _ = os.Remove(temp.Name()) }
	if walkErr != nil {
		cleanup()
		return nil, nil, walkErr
	}
	if closeErr != nil {
		cleanup()
		return nil, nil, closeErr
	}
	if closeFileErr != nil {
		cleanup()
		return nil, nil, closeFileErr
	}
	data, err := os.ReadFile(temp.Name())
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return data, cleanup, nil
}

func (e *env) cmdBundle(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(e.stderr, "usage: hosting bundle validate <file.zip|dir> [--json]")
		return 2
	}
	switch args[0] {
	case "validate":
		return e.cmdBundleValidate(args[1:])
	default:
		fmt.Fprintf(e.stderr, "unknown bundle subcommand %q\n", args[0])
		return 2
	}
}

func (e *env) cmdBundleValidate(args []string) int {
	flags := newFlagSet("bundle validate", e.stderr)
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if flags.NArg() != 1 {
		fmt.Fprintln(e.stderr, "usage: hosting bundle validate <file.zip|dir> [--json]")
		return 2
	}
	cfg, err := e.loadConfig("")
	if err != nil {
		return e.fail(err)
	}
	data, cleanup, err := e.readBundle(flags.Arg(0))
	if err != nil {
		return e.fail(err)
	}
	defer cleanup()
	temp, err := os.CreateTemp("", "bundle-validate-*.zip")
	if err != nil {
		return e.fail(err)
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return e.fail(err)
	}
	_ = temp.Close()

	limits := bundle.Limits{
		MaxBytes:            cfg.BundleMaxBytes,
		MaxExtractedBytes:   cfg.BundleMaxExtractedBytes,
		MaxFileBytes:        cfg.BundleMaxFileBytes,
		MaxFiles:            cfg.BundleMaxFiles,
		MaxCompressionRatio: cfg.BundleMaxCompressionRatio,
		MaxManifestBytes:    64 * 1024,
	}
	report, _, err := bundle.ValidateArchive(temp.Name(), limits)
	if err != nil {
		return e.fail(err)
	}
	if *jsonOut {
		_ = printJSON(e.stdout, report)
	} else {
		if report.Valid {
			fmt.Fprintf(e.stdout, "bundle is valid: %d files, %d bytes\n", report.FileCount, report.TotalBytes)
		} else {
			fmt.Fprintln(e.stdout, "bundle is invalid")
		}
		for _, issue := range report.Errors {
			fmt.Fprintf(e.stdout, "error %s %s: %s\n", issue.Code, issue.Path, issue.Message)
		}
		for _, issue := range report.Warnings {
			fmt.Fprintf(e.stdout, "warning %s %s: %s\n", issue.Code, issue.Path, issue.Message)
		}
	}
	if !report.Valid {
		return 1
	}
	return 0
}

func (e *env) cmdDeploy(args []string) int {
	flags := newFlagSet("deploy", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	expected := flags.String("expected", "", "expected active deployment ID (fetched when empty)")
	noPublish := flags.Bool("no-publish", false, "validate only, do not publish")
	idempotencyKey := flags.String("idempotency-key", "", "optional Idempotency-Key for prepare/publish")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if *siteID == "" || flags.NArg() != 1 {
		fmt.Fprintln(e.stderr, "usage: hosting deploy <file.zip|dir> --site <site-id> --token <token> [--api URL] [--no-publish]")
		return 2
	}
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	data, cleanup, err := e.readBundle(flags.Arg(0))
	defer cleanup()
	if err != nil {
		return e.fail(err)
	}
	digest := sha256.Sum256(data)
	result, err := e.runDeploy(context.Background(), client, *siteID, string(*idempotencyKey), *expected, data, hex.EncodeToString(digest[:]), !*noPublish)
	if err != nil {
		return e.fail(err)
	}
	if *jsonOut {
		_ = printJSON(e.stdout, result)
	} else {
		fmt.Fprintf(e.stdout, "deployment: %s\nstate: %s\n", result.DeploymentID, result.State)
		if result.Validated != nil {
			fmt.Fprintf(e.stdout, "validation: valid=%t errors=%d warnings=%d\n",
				result.Validated.Valid, len(result.Validated.Errors), len(result.Validated.Warnings))
		}
		if result.URL != "" {
			fmt.Fprintf(e.stdout, "url: %s\n", result.URL)
		}
	}
	return 0
}

type deployResult struct {
	DeploymentID string                  `json:"deployment_id"`
	State        string                  `json:"state"`
	Validated    *model.ValidationReport `json:"validation,omitempty"`
	URL          string                  `json:"url,omitempty"`
	ActiveBefore string                  `json:"active_before,omitempty"`
}

func (e *env) runDeploy(ctx context.Context, client *deployClient, siteID, idempotencyKey, expected string, data []byte, digest string, publish bool) (deployResult, error) {
	headers := map[string]string{}
	if idempotencyKey != "" {
		headers["Idempotency-Key"] = idempotencyKey
	}
	status, body, err := client.request(ctx, http.MethodPost,
		"/management/v1/sites/"+siteID+"/deployments",
		map[string]any{"size_bytes": len(data), "sha256": digest}, headers)
	if err != nil {
		return deployResult{}, err
	}
	if status != http.StatusCreated {
		code, message := apiError(body)
		return deployResult{}, fmt.Errorf("prepare failed (%d %s): %s", status, code, message)
	}
	var prepare struct {
		Deployment struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"deployment"`
		UploadToken string `json:"upload_token"`
	}
	if err := json.Unmarshal(body, &prepare); err != nil {
		return deployResult{}, err
	}
	if prepare.Deployment.ID == "" {
		return deployResult{}, fmt.Errorf("prepare returned no deployment id")
	}
	if prepare.UploadToken != "" {
		status, body, err = client.upload(ctx, prepare.UploadToken, data)
		if err != nil {
			return deployResult{}, err
		}
		if status != http.StatusOK {
			code, message := apiError(body)
			return deployResult{}, fmt.Errorf("upload failed (%d %s): %s", status, code, message)
		}
	}

	status, body, err = client.request(ctx, http.MethodPost,
		"/management/v1/sites/"+siteID+"/deployments/"+prepare.Deployment.ID+"/validate", nil, nil)
	if err != nil {
		return deployResult{}, err
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return deployResult{}, fmt.Errorf("validate failed (%d %s): %s", status, code, message)
	}
	var validated struct {
		Deployment deploymentView         `json:"deployment"`
		Validation model.ValidationReport `json:"validation"`
	}
	if err := json.Unmarshal(body, &validated); err != nil {
		return deployResult{}, err
	}
	result := deployResult{DeploymentID: prepare.Deployment.ID, State: validated.Deployment.State}
	result.Validated = &validated.Validation
	if !validated.Validation.Valid {
		return result, fmt.Errorf("bundle validation failed: %s", firstValidationMessage(validated.Validation))
	}
	if !publish {
		return result, nil
	}

	if expected == "" {
		status, siteBody, err := client.request(ctx, http.MethodGet, "/management/v1/sites/"+siteID, nil, nil)
		if err != nil {
			return result, err
		}
		if status != http.StatusOK {
			code, message := apiError(siteBody)
			return result, fmt.Errorf("read site failed (%d %s): %s", status, code, message)
		}
		var site struct {
			Site struct {
				ActiveDeploymentID string `json:"active_deployment_id"`
				PotentialURL       string `json:"potential_url"`
			} `json:"site"`
		}
		if err := json.Unmarshal(siteBody, &site); err != nil {
			return result, err
		}
		expected = site.Site.ActiveDeploymentID
		result.URL = site.Site.PotentialURL
	}
	result.ActiveBefore = expected
	var expectedValue any
	if expected != "" {
		expectedValue = expected
	}
	status, body, err = client.request(ctx, http.MethodPost,
		"/management/v1/sites/"+siteID+"/deployments/"+prepare.Deployment.ID+"/publish",
		map[string]any{"expected_active_deployment_id": expectedValue}, headers)
	if err != nil {
		return result, err
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return result, fmt.Errorf("publish failed (%d %s): %s", status, code, message)
	}
	var published struct {
		Deployment deploymentView `json:"deployment"`
		Site       struct {
			PotentialURL string `json:"potential_url"`
			Status       string `json:"status"`
		} `json:"site"`
	}
	if err := json.Unmarshal(body, &published); err != nil {
		return result, err
	}
	result.State = published.Deployment.State
	result.URL = published.Site.PotentialURL
	return result, nil
}

func firstValidationMessage(report model.ValidationReport) string {
	if len(report.Errors) == 0 {
		return "unknown validation error"
	}
	issue := report.Errors[0]
	if issue.Path != "" {
		return fmt.Sprintf("%s at %s: %s", issue.Code, issue.Path, issue.Message)
	}
	return fmt.Sprintf("%s: %s", issue.Code, issue.Message)
}

func (e *env) cmdDeployments(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(e.stderr, "usage: hosting deployments list --site <id> --token <token>")
		return 2
	}
	switch args[0] {
	case "list":
		return e.cmdDeploymentsList(args[1:])
	default:
		fmt.Fprintf(e.stderr, "unknown deployments subcommand %q\n", args[0])
		return 2
	}
}

func (e *env) cmdDeploymentsList(args []string) int {
	flags := newFlagSet("deployments list", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	limit := flags.Int("limit", 20, "maximum deployments")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if *siteID == "" {
		fmt.Fprintln(e.stderr, "error: --site is required")
		return 2
	}
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	status, body, err := client.request(context.Background(), http.MethodGet,
		fmt.Sprintf("/management/v1/sites/%s/deployments?limit=%d", *siteID, *limit), nil, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return e.failf("list failed (%d %s): %s", status, code, message)
	}
	if *jsonOut {
		var payload json.RawMessage = body
		_, _ = e.stdout.Write(payload)
		fmt.Fprintln(e.stdout)
		return 0
	}
	var list struct {
		Deployments []deploymentView `json:"deployments"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return e.fail(err)
	}
	if len(list.Deployments) == 0 {
		fmt.Fprintln(e.stdout, "no deployments")
		return 0
	}
	for _, deployment := range list.Deployments {
		fmt.Fprintf(e.stdout, "%s  state=%s  files=%d  bytes=%d\n",
			deployment.ID, deployment.State, deployment.FileCount, deployment.TotalBytes)
	}
	return 0
}

func (e *env) cmdRollback(args []string) int {
	flags := newFlagSet("rollback", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	deploymentID := flags.String("deployment", "", "deployment ID to activate (required)")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	expected := flags.String("expected", "", "expected active deployment ID (fetched when empty)")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if *siteID == "" || *deploymentID == "" {
		fmt.Fprintln(e.stderr, "error: --site and --deployment are required")
		return 2
	}
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	ctx := context.Background()
	expectedActive := *expected
	if expectedActive == "" {
		status, body, err := client.request(ctx, http.MethodGet, "/management/v1/sites/"+*siteID, nil, nil)
		if err != nil {
			return e.fail(err)
		}
		if status != http.StatusOK {
			code, message := apiError(body)
			return e.failf("read site failed (%d %s): %s", status, code, message)
		}
		var site struct {
			Site struct {
				ActiveDeploymentID string `json:"active_deployment_id"`
			} `json:"site"`
		}
		if err := json.Unmarshal(body, &site); err != nil {
			return e.fail(err)
		}
		expectedActive = site.Site.ActiveDeploymentID
	}
	var expectedValue any
	if expectedActive != "" {
		expectedValue = expectedActive
	}
	status, body, err := client.request(ctx, http.MethodPost,
		"/management/v1/sites/"+*siteID+"/deployments/"+*deploymentID+"/rollback",
		map[string]any{"expected_active_deployment_id": expectedValue}, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return e.failf("rollback failed (%d %s): %s", status, code, message)
	}
	var result struct {
		Deployment deploymentView `json:"deployment"`
		Site       struct {
			PotentialURL string `json:"potential_url"`
		} `json:"site"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return e.fail(err)
	}
	if *jsonOut {
		_ = printJSON(e.stdout, map[string]any{
			"deployment_id": result.Deployment.ID,
			"state":         result.Deployment.State,
			"url":           result.Site.PotentialURL,
		})
		return 0
	}
	fmt.Fprintf(e.stdout, "rolled back to %s (state %s)\n", result.Deployment.ID, result.Deployment.State)
	if result.Site.PotentialURL != "" {
		fmt.Fprintf(e.stdout, "url: %s\n", result.Site.PotentialURL)
	}
	return 0
}

func envOr(getenv func(string) (string, bool), key, fallback string) string {
	if value, ok := getenv(key); ok && strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return fallback
}
