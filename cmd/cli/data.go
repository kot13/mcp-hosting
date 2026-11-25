package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

func (e *env) cmdCollections(args []string) int {
	if len(args) == 0 || args[0] != "list" {
		fmt.Fprintln(e.stderr, "usage: hosting collections list --site <id> --token <token> [--json]")
		return 2
	}
	flags := newFlagSet("collections list", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := parseFlexible(flags, args[1:]); err != nil {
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
		"/management/v1/sites/"+*siteID+"/collections", nil, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return e.failf("collections list failed (%d %s): %s", status, code, message)
	}
	if *jsonOut {
		_, _ = e.stdout.Write(body)
		fmt.Fprintln(e.stdout)
		return 0
	}
	var list struct {
		Revision int `json:"revision"`
		Items    []struct {
			Name   string   `json:"name"`
			Fields []string `json:"fields"`
			Public bool     `json:"public_read"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return e.fail(err)
	}
	fmt.Fprintf(e.stdout, "revision %d\n", list.Revision)
	if len(list.Items) == 0 {
		fmt.Fprintln(e.stdout, "no collections")
		return 0
	}
	for _, item := range list.Items {
		visibility := "private"
		if item.Public {
			visibility = "public-read"
		}
		fmt.Fprintf(e.stdout, "%s  %s  fields=%s\n", item.Name, visibility, strings.Join(item.Fields, ","))
	}
	return 0
}

func (e *env) cmdSchema(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(e.stderr, "usage: hosting schema show|plan|apply --site <id> ...")
		return 2
	}
	switch args[0] {
	case "show":
		return e.cmdSchemaShow(args[1:])
	case "plan":
		return e.cmdSchemaPlan(args[1:])
	case "apply":
		return e.cmdSchemaApply(args[1:])
	default:
		fmt.Fprintf(e.stderr, "unknown schema subcommand %q\n", args[0])
		return 2
	}
}

func (e *env) cmdSchemaShow(args []string) int {
	flags := newFlagSet("schema show", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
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
		"/management/v1/sites/"+*siteID+"/schema", nil, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return e.failf("schema show failed (%d %s): %s", status, code, message)
	}
	_, _ = e.stdout.Write(body)
	fmt.Fprintln(e.stdout)
	return 0
}

func (e *env) cmdSchemaPlan(args []string) int {
	flags := newFlagSet("schema plan", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	file := flags.String("file", "", "collections declaration (required)")
	expected := flags.Int("expected-revision", 0, "expected current revision (0 = current)")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if *siteID == "" || *file == "" {
		fmt.Fprintln(e.stderr, "error: --site and --file are required")
		return 2
	}
	declaration, err := os.ReadFile(*file)
	if err != nil {
		return e.fail(err)
	}
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	status, body, err := client.request(context.Background(), http.MethodPost,
		"/management/v1/sites/"+*siteID+"/schema/plan",
		map[string]any{"expected_revision": *expected, "schema": json.RawMessage(declaration)}, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		if code == "unsupported_change" || code == "access_change_requires_explicit_apply" {
			_, _ = e.stderr.Write(body)
			fmt.Fprintln(e.stderr)
			return 1
		}
		return e.failf("schema plan failed (%d %s): %s", status, code, message)
	}
	if *jsonOut {
		_, _ = e.stdout.Write(body)
		fmt.Fprintln(e.stdout)
		return 0
	}
	var plan struct {
		PlanID         string `json:"plan_id"`
		BaseRevision   int    `json:"base_revision"`
		TargetRevision int    `json:"target_revision"`
		Status         string `json:"status"`
		Diff           struct {
			Changes []struct {
				Kind       string `json:"kind"`
				Collection string `json:"collection"`
				Field      string `json:"field"`
			} `json:"changes"`
		} `json:"diff"`
	}
	if err := json.Unmarshal(body, &plan); err != nil {
		return e.fail(err)
	}
	if plan.Status == "" {
		fmt.Fprintln(e.stdout, "no changes")
		return 0
	}
	fmt.Fprintf(e.stdout, "plan: %s\nrevision: %d -> %d\n", plan.PlanID, plan.BaseRevision, plan.TargetRevision)
	for _, change := range plan.Diff.Changes {
		target := change.Collection
		if change.Field != "" {
			target += "." + change.Field
		}
		fmt.Fprintf(e.stdout, "  %s %s\n", change.Kind, target)
	}
	return 0
}

func (e *env) cmdSchemaApply(args []string) int {
	flags := newFlagSet("schema apply", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	planID := flags.String("plan-id", "", "plan ID from schema plan (required)")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if *siteID == "" || *planID == "" {
		fmt.Fprintln(e.stderr, "error: --site and --plan-id are required")
		return 2
	}
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	status, body, err := client.request(context.Background(), http.MethodPost,
		"/management/v1/sites/"+*siteID+"/schema/apply",
		map[string]any{"plan_id": *planID}, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return e.failf("schema apply failed (%d %s): %s", status, code, message)
	}
	if *jsonOut {
		_, _ = e.stdout.Write(body)
		fmt.Fprintln(e.stdout)
		return 0
	}
	var result struct {
		Revision int `json:"revision"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return e.fail(err)
	}
	fmt.Fprintf(e.stdout, "applied, revision %d\n", result.Revision)
	return 0
}

func (e *env) cmdRecords(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(e.stderr, "usage: hosting records list|get|upsert|delete --site <id> --collection <name> ...")
		return 2
	}
	switch args[0] {
	case "list":
		return e.cmdRecordsList(args[1:])
	case "get":
		return e.cmdRecordsGet(args[1:])
	case "upsert":
		return e.cmdRecordsUpsert(args[1:])
	case "delete":
		return e.cmdRecordsDelete(args[1:])
	default:
		fmt.Fprintf(e.stderr, "unknown records subcommand %q\n", args[0])
		return 2
	}
}

func (e *env) cmdRecordsList(args []string) int {
	flags := newFlagSet("records list", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	collection := flags.String("collection", "", "collection name (required)")
	limit := flags.Int("limit", 20, "maximum records")
	offset := flags.Int("offset", 0, "pagination offset")
	sortField := flags.String("sort", "", "sort field")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if *siteID == "" || *collection == "" {
		fmt.Fprintln(e.stderr, "error: --site and --collection are required")
		return 2
	}
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	path := fmt.Sprintf("/management/v1/sites/%s/collections/%s/records?limit=%d&offset=%d",
		*siteID, *collection, *limit, *offset)
	if *sortField != "" {
		path += "&sort=" + *sortField
	}
	status, body, err := client.request(context.Background(), http.MethodGet, path, nil, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return e.failf("records list failed (%d %s): %s", status, code, message)
	}
	if *jsonOut {
		_, _ = e.stdout.Write(body)
		fmt.Fprintln(e.stdout)
		return 0
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return e.fail(err)
	}
	for _, item := range list.Items {
		encoded, _ := json.Marshal(item)
		fmt.Fprintln(e.stdout, string(encoded))
	}
	return 0
}

func (e *env) cmdRecordsGet(args []string) int {
	flags := newFlagSet("records get", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	collection := flags.String("collection", "", "collection name (required)")
	recordID := flags.String("id", "", "record ID (required)")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if *siteID == "" || *collection == "" || *recordID == "" {
		fmt.Fprintln(e.stderr, "error: --site, --collection and --id are required")
		return 2
	}
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	status, body, err := client.request(context.Background(), http.MethodGet,
		"/management/v1/sites/"+*siteID+"/collections/"+*collection+"/records/"+*recordID, nil, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return e.failf("records get failed (%d %s): %s", status, code, message)
	}
	_, _ = e.stdout.Write(body)
	fmt.Fprintln(e.stdout)
	return 0
}

func (e *env) cmdRecordsUpsert(args []string) int {
	flags := newFlagSet("records upsert", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	collection := flags.String("collection", "", "collection name (required)")
	file := flags.String("file", "", "JSON file with a records array (required)")
	partial := flags.Bool("partial", false, "keep fields that are not provided")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if *siteID == "" || *collection == "" || *file == "" {
		fmt.Fprintln(e.stderr, "error: --site, --collection and --file are required")
		return 2
	}
	payload, err := os.ReadFile(*file)
	if err != nil {
		return e.fail(err)
	}
	var records []map[string]any
	if err := json.Unmarshal(payload, &records); err != nil {
		return e.failf("--file must contain a JSON array of records: %v", err)
	}
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	status, body, err := client.request(context.Background(), http.MethodPost,
		"/management/v1/sites/"+*siteID+"/collections/"+*collection+"/records:upsert",
		map[string]any{"records": records, "partial": *partial}, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return e.failf("records upsert failed (%d %s): %s", status, code, message)
	}
	if *jsonOut {
		_, _ = e.stdout.Write(body)
		fmt.Fprintln(e.stdout)
		return 0
	}
	var result struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return e.fail(err)
	}
	fmt.Fprintf(e.stdout, "upserted %d record(s)\n", result.Count)
	return 0
}

func (e *env) cmdRecordsDelete(args []string) int {
	flags := newFlagSet("records delete", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	collection := flags.String("collection", "", "collection name (required)")
	ids := flags.String("ids", "", "comma-separated record IDs (required)")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	confirm := flags.Bool("confirm", false, "confirm deletion")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if *siteID == "" || *collection == "" || *ids == "" {
		fmt.Fprintln(e.stderr, "error: --site, --collection and --ids are required")
		return 2
	}
	if !*confirm {
		fmt.Fprintln(e.stderr, "error: deletion requires --confirm")
		return 2
	}
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	status, body, err := client.request(context.Background(), http.MethodPost,
		"/management/v1/sites/"+*siteID+"/collections/"+*collection+"/records:delete",
		map[string]any{"ids": strings.Split(*ids, ","), "confirm": true}, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return e.failf("records delete failed (%d %s): %s", status, code, message)
	}
	var result struct {
		Deleted int `json:"deleted"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return e.fail(err)
	}
	fmt.Fprintf(e.stdout, "deleted %d record(s)\n", result.Deleted)
	return 0
}

func (e *env) cmdMedia(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(e.stderr, "usage: hosting media upload|list|publish|delete --site <id> ...")
		return 2
	}
	switch args[0] {
	case "upload":
		return e.cmdMediaUpload(args[1:])
	case "list":
		return e.cmdMediaList(args[1:])
	case "publish":
		return e.cmdMediaPublish(args[1:])
	case "delete":
		return e.cmdMediaDelete(args[1:])
	default:
		fmt.Fprintf(e.stderr, "unknown media subcommand %q\n", args[0])
		return 2
	}
}

func (e *env) cmdMediaUpload(args []string) int {
	flags := newFlagSet("media upload", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	file := flags.String("file", "", "file to upload (required)")
	mime := flags.String("mime", "", "MIME type (required)")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if *siteID == "" || *file == "" || *mime == "" {
		fmt.Fprintln(e.stderr, "error: --site, --file and --mime are required")
		return 2
	}
	body, err := os.ReadFile(*file)
	if err != nil {
		return e.fail(err)
	}
	sum := sha256.Sum256(body)
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	status, response, err := client.request(context.Background(), http.MethodPost,
		"/management/v1/sites/"+*siteID+"/media",
		map[string]any{"mime": *mime, "size_bytes": len(body), "sha256": hex.EncodeToString(sum[:])}, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusCreated {
		code, message := apiError(response)
		return e.failf("media prepare failed (%d %s): %s", status, code, message)
	}
	var prepared struct {
		MediaID     string `json:"media_id"`
		UploadToken string `json:"upload_token"`
	}
	if err := json.Unmarshal(response, &prepared); err != nil {
		return e.fail(err)
	}
	request, err := http.NewRequest(http.MethodPut,
		client.base+"/management/v1/media-uploads/"+prepared.UploadToken, strings.NewReader(string(body)))
	if err != nil {
		return e.fail(err)
	}
	request.Header.Set("Content-Type", "application/octet-stream")
	// Media uploads are authenticated by the scoped credential, not the bearer.
	uploaded, err := (&http.Client{Timeout: 5 * time.Minute}).Do(request)
	if err != nil {
		return e.fail(err)
	}
	defer func() { _ = uploaded.Body.Close() }()
	uploadBody, _ := io.ReadAll(io.LimitReader(uploaded.Body, 1<<20))
	if uploaded.StatusCode != http.StatusOK {
		code, message := apiError(uploadBody)
		return e.failf("media upload failed (%d %s): %s", uploaded.StatusCode, code, message)
	}
	if *jsonOut {
		_, _ = e.stdout.Write(uploadBody)
		fmt.Fprintln(e.stdout)
		return 0
	}
	fmt.Fprintf(e.stdout, "media: %s\n", prepared.MediaID)
	return 0
}

func (e *env) cmdMediaList(args []string) int {
	flags := newFlagSet("media list", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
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
		"/management/v1/sites/"+*siteID+"/media", nil, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return e.failf("media list failed (%d %s): %s", status, code, message)
	}
	if *jsonOut {
		_, _ = e.stdout.Write(body)
		fmt.Fprintln(e.stdout)
		return 0
	}
	var list struct {
		Items []struct {
			ID     string `json:"id"`
			MIME   string `json:"mime"`
			Size   int64  `json:"size"`
			Public bool   `json:"public"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return e.fail(err)
	}
	for _, item := range list.Items {
		visibility := "private"
		if item.Public {
			visibility = "public"
		}
		fmt.Fprintf(e.stdout, "%s  %s  %d bytes  %s\n", item.ID, item.MIME, item.Size, visibility)
	}
	return 0
}

func (e *env) cmdMediaPublish(args []string) int {
	flags := newFlagSet("media publish", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	mediaID := flags.String("id", "", "media ID (required)")
	private := flags.Bool("private", false, "unpublish instead of publish")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if *siteID == "" || *mediaID == "" {
		fmt.Fprintln(e.stderr, "error: --site and --id are required")
		return 2
	}
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	status, body, err := client.request(context.Background(), http.MethodPost,
		"/management/v1/sites/"+*siteID+"/media/"+*mediaID+"/publish",
		map[string]any{"public": !*private}, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return e.failf("media publish failed (%d %s): %s", status, code, message)
	}
	state := "published"
	if *private {
		state = "unpublished"
	}
	fmt.Fprintf(e.stdout, "%s %s\n", *mediaID, state)
	return 0
}

func (e *env) cmdMediaDelete(args []string) int {
	flags := newFlagSet("media delete", e.stderr)
	siteID := flags.String("site", "", "site ID (required)")
	mediaID := flags.String("id", "", "media ID (required)")
	apiURL := flags.String("api", envOr(e.getenv, "HOSTING_API_URL", "http://127.0.0.1:8080"), "management API URL")
	token := flags.String("token", envOr(e.getenv, "HOSTING_API_TOKEN", ""), "management token")
	if err := parseFlexible(flags, args); err != nil {
		return 2
	}
	if *siteID == "" || *mediaID == "" {
		fmt.Fprintln(e.stderr, "error: --site and --id are required")
		return 2
	}
	client, err := newDeployClient(*apiURL, *token)
	if err != nil {
		return e.fail(err)
	}
	status, body, err := client.request(context.Background(), http.MethodDelete,
		"/management/v1/sites/"+*siteID+"/media/"+*mediaID, nil, nil)
	if err != nil {
		return e.fail(err)
	}
	if status != http.StatusOK {
		code, message := apiError(body)
		return e.failf("media delete failed (%d %s): %s", status, code, message)
	}
	fmt.Fprintf(e.stdout, "deleted %s\n", *mediaID)
	return 0
}
