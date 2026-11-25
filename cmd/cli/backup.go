package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/backup"
)

func (e *env) cmdBackup(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(e.stderr, "usage: hosting backup create|list|verify|restore")
		return 2
	}
	switch args[0] {
	case "create":
		return e.cmdBackupCreate(args[1:])
	case "list":
		return e.cmdBackupList(args[1:])
	case "verify":
		return e.cmdBackupVerify(args[1:])
	case "restore":
		return e.cmdBackupRestore(args[1:])
	default:
		fmt.Fprintf(e.stderr, "unknown backup subcommand %q\n", args[0])
		return 2
	}
}

func (e *env) openBackupApp(dataDir string) (*backupApp, int) {
	cfg, err := e.loadConfig(dataDir)
	if err != nil {
		return nil, e.fail(err)
	}
	ctx, cancel := contextWithSignals()
	application, closeFn, err := e.openApp(ctx, cfg)
	if err != nil {
		cancel()
		return nil, e.fail(err)
	}
	return &backupApp{app: application, close: func() { cancel(); closeFn() }, ctx: ctx}, 0
}

type backupApp struct {
	app   *app.App
	close func()
	ctx   context.Context
}

func (e *env) cmdBackupCreate(args []string) int {
	flags := newFlagSet("backup create", e.stderr)
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	handle, code := e.openBackupApp(*dataDir)
	if code != 0 {
		return code
	}
	defer handle.close()
	record, err := handle.app.Backup.Create(handle.ctx)
	if err != nil {
		return e.fail(err)
	}
	if *jsonOut {
		_ = printJSON(e.stdout, record)
		return 0
	}
	fmt.Fprintf(e.stdout, "backup: %s\nfile:   %s\nsha256: %s\nsize:   %d\nencrypted: %v\nexternal: %s\n",
		record.ID, record.FileName, record.SHA256, record.SizeBytes, record.Encrypted, record.ExternalState)
	return 0
}

func (e *env) cmdBackupList(args []string) int {
	flags := newFlagSet("backup list", e.stderr)
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	handle, code := e.openBackupApp(*dataDir)
	if code != 0 {
		return code
	}
	defer handle.close()
	records, err := handle.app.Backup.List(handle.ctx, 100)
	if err != nil {
		return e.fail(err)
	}
	if *jsonOut {
		_ = printJSON(e.stdout, map[string]any{"items": records})
		return 0
	}
	for _, record := range records {
		fmt.Fprintf(e.stdout, "%s  %-12s %-9s %10d  %s\n", record.ID, record.Kind, record.State, record.SizeBytes, record.FileName)
	}
	return 0
}

func (e *env) cmdBackupVerify(args []string) int {
	flags := newFlagSet("backup verify", e.stderr)
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	id := flags.String("id", "", "backup id")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *id == "" {
		fmt.Fprintln(e.stderr, "usage: hosting backup verify --id <id>")
		return 2
	}
	handle, code := e.openBackupApp(*dataDir)
	if code != 0 {
		return code
	}
	defer handle.close()
	if err := handle.app.Backup.Verify(handle.ctx, *id); err != nil {
		return e.fail(err)
	}
	fmt.Fprintln(e.stdout, "backup verified")
	return 0
}

func (e *env) cmdBackupRestore(args []string) int {
	flags := newFlagSet("backup restore", e.stderr)
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	id := flags.String("id", "", "backup id (requires the source platform database)")
	archive := flags.String("archive", "", "snapshot file (.tar.gz or .tar.gz.enc) for disaster recovery")
	keyFile := flags.String("key-file", "", "file containing the base64 BACKUP_KEY for an encrypted archive")
	target := flags.String("target-dir", "", "empty directory for the restored installation")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *target == "" {
		fmt.Fprintln(e.stderr, "usage: hosting backup restore (--id <id> | --archive <file>) --target-dir <empty dir> [--key-file key]")
		return 2
	}
	if *archive != "" {
		return e.restoreFromArchive(*archive, *keyFile, *target)
	}
	if *id == "" {
		fmt.Fprintln(e.stderr, "usage: hosting backup restore (--id <id> | --archive <file>) --target-dir <empty dir>")
		return 2
	}
	handle, code := e.openBackupApp(*dataDir)
	if code != 0 {
		return code
	}
	defer handle.close()
	manifest, err := handle.app.Backup.RestoreToDirectory(handle.ctx, *id, *target)
	if err != nil {
		if errors.Is(err, backup.ErrTargetExists) {
			fmt.Fprintln(e.stderr, "target directory must be empty")
			return 1
		}
		return e.fail(err)
	}
	fmt.Fprintf(e.stdout, "restored %d files (format %d) into %s\n", len(manifest.Files), manifest.Format, *target)
	fmt.Fprintln(e.stdout, "Next: start Core with MCP_HOSTING_DATA_DIR pointing at the target directory.")
	return 0
}

// restoreFromArchive performs disaster recovery without the source Platform DB:
// only the external archive and the separately stored key are required.
func (e *env) restoreFromArchive(archive, keyFile, target string) int {
	encoded := ""
	if keyFile != "" {
		content, err := os.ReadFile(keyFile)
		if err != nil {
			return e.fail(err)
		}
		encoded = string(content)
	} else if value, ok := e.getenv("BACKUP_KEY"); ok {
		encoded = value
	}
	key, err := backup.DecodeKey(encoded)
	if err != nil {
		return e.fail(err)
	}
	ctx, cancel := contextWithSignals()
	defer cancel()
	manifest, err := backup.RestoreArchive(ctx, archive, target, key, time.Now())
	if err != nil {
		if errors.Is(err, backup.ErrTargetExists) {
			fmt.Fprintln(e.stderr, "target directory must be empty")
			return 1
		}
		return e.fail(err)
	}
	fmt.Fprintf(e.stdout, "restored %d files (format %d) into %s\n", len(manifest.Files), manifest.Format, target)
	fmt.Fprintln(e.stdout, "Next: start Core with MCP_HOSTING_DATA_DIR pointing at the target directory.")
	return 0
}

func (e *env) cmdExport(args []string) int {
	flags := newFlagSet("export", e.stderr)
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	siteID := flags.String("site", "", "site id")
	output := flags.String("output", "", "output archive path")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *siteID == "" {
		fmt.Fprintln(e.stderr, "usage: hosting export --site <id> [--output path]")
		return 2
	}
	handle, code := e.openBackupApp(*dataDir)
	if code != 0 {
		return code
	}
	defer handle.close()
	record, err := handle.app.Backup.ExportSite(handle.ctx, *siteID, *output)
	if err != nil {
		return e.fail(err)
	}
	if *jsonOut {
		_ = printJSON(e.stdout, record)
		return 0
	}
	fmt.Fprintf(e.stdout, "export: %s\nfile:   %s\nsha256: %s\n", record.ID, record.FileName, record.SHA256)
	return 0
}
