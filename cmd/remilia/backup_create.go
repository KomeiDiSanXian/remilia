package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/backup"
	"github.com/KomeiDiSanXian/remilia/v2/internal/app"
	"github.com/KomeiDiSanXian/remilia/v2/plugin"
	"github.com/KomeiDiSanXian/remilia/v2/secret/envelope"
	"github.com/KomeiDiSanXian/remilia/v2/state"
	"github.com/KomeiDiSanXian/remilia/v2/state/schema"
)

type backupCreateOptions struct {
	ConfigPath         string
	Out                string
	Account            string
	Offline            bool
	LeaseProtected     bool
	IncludeMedia       bool
	IncludeCache       bool
	IncludePluginScope bool
	// guardHooks 仅用于包内确定性测试注入租约/时钟；CLI 解析不设置。
	guardHooks ownershipGuardHooks
}

func parseBackupCreateArgs(args []string, stderr io.Writer) (backupCreateOptions, error) {
	opts := backupCreateOptions{ConfigPath: "config.v2.yaml"}
	fs := flag.NewFlagSet("backup create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.ConfigPath, "config", "config.v2.yaml", "v2 config path")
	fs.StringVar(&opts.Out, "out", "", "output archive path")
	fs.StringVar(&opts.Account, "account", "", "account to back up: tenant/platform/account (default: all accounts)")
	fs.BoolVar(&opts.Offline, "offline", false, "explicit offline mode (operator confirms node/account is stopped)")
	fs.BoolVar(&opts.LeaseProtected, "lease-protected", false, "hold account leases during backup (fails if actively owned)")
	fs.BoolVar(&opts.IncludeMedia, "include-media", false, "include local media cache as a separate manifest component (excluded by default)")
	fs.BoolVar(&opts.IncludeCache, "include-cache", false, "include rebuildable cache state namespaces (excluded by default)")
	fs.BoolVar(&opts.IncludePluginScope, "include-plugin-scope", false, "include node/cluster plugin-scope state (@node/<id>/..., @cluster/...) as a separate manifest component (excluded by default)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: remilia backup create --out <archive> [--config path] [--account tenant/platform/account] [--offline | --lease-protected] [--include-media] [--include-cache] [--include-plugin-scope]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() > 0 {
		if fs.NArg() == 1 && strings.TrimSpace(opts.Out) == "" {
			opts.Out = fs.Arg(0)
		} else {
			return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
		}
	}
	if strings.TrimSpace(opts.Out) == "" {
		return opts, errors.New("--out <archive> is required")
	}
	if _, err := resolveConsistencyMode(opts.Offline, opts.LeaseProtected); err != nil {
		return opts, err
	}
	return opts, nil
}

func runBackupCreate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseBackupCreateArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "backup create: %v\n", err)
		return 2
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := app.LoadConfig(opts.ConfigPath)
	if err != nil {
		fmt.Fprintf(stderr, "backup create: load config: %v\n", err)
		return 1
	}
	if err := executeBackupCreate(ctx, cfg, opts, stdout); err != nil {
		printRedactedError(stderr, "backup create", err, cfg)
		return 1
	}
	return 0
}

func executeBackupCreate(ctx context.Context, cfg *app.Config, opts backupCreateOptions, stdout io.Writer) (retErr error) {
	accounts, err := selectConfigAccounts(cfg, opts.Account)
	if err != nil {
		return err
	}
	if opts.IncludeMedia {
		if cfg.Media.BackendKind() == "object" {
			return errors.New("--include-media does not support media.backend=object archives; use local media.dir")
		}
		if !cfg.Media.Enabled() {
			return errors.New("--include-media requires media.dir to be configured")
		}
	}
	if info, err := os.Stat(opts.Out); err == nil {
		if info.IsDir() {
			return fmt.Errorf("archive path %s is a directory", opts.Out)
		}
		return fmt.Errorf("archive %s already exists; choose a new path (existing archives are never overwritten)", opts.Out)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect archive path: %w", err)
	}
	var ring *envelope.Keyring
	if cfg.EncryptsBackups() {
		ring, err = cfg.EncryptionKeyring()
		if err != nil {
			return err
		}
	}
	refs := accountRefs(accounts)
	guard, err := acquireOwnershipGuardWith(ctx, cfg, refs, opts.Offline, opts.LeaseProtected, opts.guardHooks)
	if err != nil {
		return err
	}
	ctx = guard.Context()
	defer func() {
		retErr = errors.Join(retErr, guard.Close())
	}()
	if err := ctx.Err(); err != nil {
		return err
	}

	now := time.Now().UTC()
	accountKeys := make([]string, 0, len(accounts))
	for _, ac := range accounts {
		accountKeys = append(accountKeys, ac.AccountRef().Key())
	}
	sort.Strings(accountKeys)

	type groupedRecords struct {
		account string
		name    string
		kind    string
		records []backup.StateRecord
	}
	groups := make(map[string]*groupedRecords)
	var excluded []backup.ExcludedComponent
	unknownSeen := make(map[string]struct{})
	var unknownNamespaces []string
	var schemaIssues []schema.Issue
	addSchemaIssue := func(err error) {
		if schemaErr, ok := errors.AsType[*schema.Error](err); ok {
			schemaIssues = append(schemaIssues, schemaErr.Issues...)
		}
	}
	addUnknown := func(account, logical string) {
		item := account + "/" + logical
		if _, ok := unknownSeen[item]; ok {
			return
		}
		unknownSeen[item] = struct{}{}
		unknownNamespaces = append(unknownNamespaces, item)
	}
	excludedSeen := make(map[string]struct{})
	addExcluded := func(item backup.ExcludedComponent) {
		key := item.Account + "\x00" + item.Name + "\x00" + item.Flag
		if _, ok := excludedSeen[key]; ok {
			return
		}
		excludedSeen[key] = struct{}{}
		excluded = append(excluded, item)
	}
	backend := normalizeStateBackend(cfg.State.Backend)
	sharedRedis := backend == "redis"
	totalRecords := 0
	for _, ac := range accounts {
		if err := ctx.Err(); err != nil {
			return err
		}
		ref := ac.AccountRef()
		accountKey := ref.Key()
		store, closeStore, err := app.OpenStateStore(ctx, cfg, ac, app.StateBackendSpec{})
		if err != nil {
			return fmt.Errorf("open state for account %s: %w", accountKey, err)
		}
		entries, snapshotErr := state.SnapshotFiltered(ctx, store, namespaceFilterPrefix(sharedRedis, accountKey))
		closeErr := closeStore()
		if err := errors.Join(snapshotErr, closeErr); err != nil {
			return fmt.Errorf("snapshot state for account %s: %w", accountKey, err)
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			ns := entry.Namespace
			if !strings.HasPrefix(ns, accountKey+"/") {
				return fmt.Errorf("%w: namespace %q is outside account scope %q",
					backup.ErrScopeViolation, ns, accountKey)
			}
			logical := ns
			if after, ok := strings.CutPrefix(ns, accountKey+"/"); ok {
				logical = after
			}
			compName, kind := classifyStateNamespace(logical)
			if !stateNamespaceKnown(logical) {
				addUnknown(accountKey, logical)
			}
			if schemaErr := schema.Check(ns, entry.Key, entry.Value); schemaErr != nil {
				// 备份保留原始记录并在 manifest/输出报告版本不兼容；不静默丢弃。
				addSchemaIssue(schemaErr)
			}
			if kind == backup.KindRebuildable && !opts.IncludeCache {
				addExcluded(backup.ExcludedComponent{
					Name:    compName,
					Account: accountKey,
					Reason:  "rebuildable cache state is excluded by default",
					Flag:    "--include-cache",
				})
				continue
			}
			key := accountKey + "\x00" + compName + "\x00" + kind
			group := groups[key]
			if group == nil {
				group = &groupedRecords{account: accountKey, name: compName, kind: kind}
				groups[key] = group
			}
			group.records = append(group.records, backupRecordFromState(entry))
			totalRecords++
		}
	}
	if !opts.IncludeMedia {
		addExcluded(backup.ExcludedComponent{
			Name:   "media",
			Reason: "media cache is rebuildable and excluded by default",
			Flag:   "--include-media",
		})
	}
	archiveEntries := make([]backup.ArchiveEntry, 0, len(groups)+2)
	if opts.IncludePluginScope {
		// #677：node/cluster 插件状态位于账号作用域之外的保留前缀，显式加入为
		// 独立 plugin-scope 组件（scope backup:plugin-state），默认仍排除。
		scope := backup.PluginScopeScope()
		pluginScopeEntries, err := snapshotPluginScopeState(ctx, cfg, app.PluginScopeStoreSpec{})
		if err != nil {
			return fmt.Errorf("snapshot plugin-scope state: %w", err)
		}
		for _, entry := range pluginScopeEntries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !backup.ValidPluginScopeNamespace(entry.Namespace) {
				return fmt.Errorf("%w: plugin-scope namespace %q is outside @node/<id>/ or @cluster/ scope",
					backup.ErrScopeViolation, entry.Namespace)
			}
			if schemaErr := schema.Check(entry.Namespace, entry.Key, entry.Value); schemaErr != nil {
				addSchemaIssue(schemaErr)
			}
		}
		records := make([]backup.StateRecord, 0, len(pluginScopeEntries))
		for _, entry := range pluginScopeEntries {
			records = append(records, backupRecordFromState(entry))
		}
		encMeta := backup.EncryptionMetadata(scope, ring)
		archiveEntries = append(archiveEntries, backup.ArchiveEntry{
			Component: backup.Component{
				ID:              "node/plugin-scope",
				Name:            "plugin-scope",
				Kind:            backup.KindPluginScope,
				Format:          backup.StatePayloadFormat,
				Records:         len(records),
				DefaultExcluded: true,
				IncludedBy:      "--include-plugin-scope",
				Encryption:      encMeta,
			},
			Encode: func(w io.Writer) error {
				return backup.EncodeStateRecords(ctx, w, scope, ring, records)
			},
		})
		totalRecords += len(records)
	} else {
		// #629：node/cluster 插件状态位于账号作用域之外的保留前缀，默认不进入
		// 账号备份组件；明确报告排除并提供 --include-plugin-scope。
		nodePrefix, err := app.PluginStateScopePrefix(plugin.ScopeNode, cfg.Node.ID)
		if err != nil {
			return fmt.Errorf("resolve node plugin-state scope: %w", err)
		}
		addExcluded(backup.ExcludedComponent{
			Name:    "node-plugin-state",
			Account: nodePrefix,
			Reason:  "node/cluster plugin state is stored outside account backup scope; include with --include-plugin-scope or migrate/back up the configured state backend separately",
			Flag:    "--include-plugin-scope",
		})
		addExcluded(backup.ExcludedComponent{
			Name:    "cluster-plugin-state",
			Account: app.ClusterScopePrefix,
			Reason:  "node/cluster plugin state is stored outside account backup scope; include with --include-plugin-scope or migrate/back up the configured state backend separately",
			Flag:    "--include-plugin-scope",
		})
	}
	sort.Slice(excluded, func(i, j int) bool {
		if excluded[i].Account != excluded[j].Account {
			return excluded[i].Account < excluded[j].Account
		}
		if excluded[i].Name != excluded[j].Name {
			return excluded[i].Name < excluded[j].Name
		}
		return excluded[i].Flag < excluded[j].Flag
	})
	groupKeys := make([]string, 0, len(groups))
	for key := range groups {
		groupKeys = append(groupKeys, key)
	}
	sort.Strings(groupKeys)
	for _, key := range groupKeys {
		group := groups[key]
		records := group.records
		scope := backup.AccountScope(group.account)
		encMeta := backup.EncryptionMetadata(scope, ring)
		archiveEntries = append(archiveEntries, backup.ArchiveEntry{
			Component: backup.Component{
				ID:         group.account + "/" + group.name,
				Name:       group.name,
				Kind:       group.kind,
				Account:    group.account,
				Format:     backup.StatePayloadFormat,
				Records:    len(records),
				Encryption: encMeta,
			},
			Encode: func(w io.Writer) error {
				return backup.EncodeStateRecords(ctx, w, scope, ring, records)
			},
		})
	}
	if opts.IncludeMedia {
		sources, err := backup.CollectMediaSources(cfg.Media.Dir)
		if err != nil {
			return err
		}
		scope := backup.MediaScope("")
		encMeta := backup.EncryptionMetadata(scope, ring)
		archiveEntries = append(archiveEntries, backup.ArchiveEntry{
			Component: backup.Component{
				ID:              "node/media",
				Name:            "media",
				Kind:            backup.KindMedia,
				Format:          backup.MediaPayloadFormat,
				Records:         len(sources),
				DefaultExcluded: true,
				IncludedBy:      "--include-media",
				Encryption:      encMeta,
			},
			Encode: func(w io.Writer) error {
				return backup.EncodeMediaSources(ctx, w, scope, ring, cfg.Media.Dir, sources)
			},
		})
	}
	sort.Strings(unknownNamespaces)
	manifest := backup.Manifest{
		Format:            backup.Format,
		SchemaVersion:     backup.SchemaVersion,
		CreatedAt:         now,
		UnknownNamespaces: unknownNamespaces,
		StateSchemaIssues: schemaIssues,
		Tool: backup.ToolInfo{
			DistributionVersion: resolvedDistributionVersion(),
			FrameworkVersion:    resolvedFrameworkVersion(),
			Commit:              commit,
		},
		Source: backup.SourceInfo{
			Backend:     backend,
			StateFormat: "state/v1",
			Accounts:    append([]string(nil), accountKeys...),
		},
		Accounts: accountKeys,
		Excluded: excluded,
	}
	if ring != nil {
		manifest.Encryption = backup.EncryptionSummary{
			Enabled:   true,
			Algorithm: backup.EncryptionAlgorithm,
			KeyIDs:    []string{ring.ActiveKeyID()},
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := backup.WriteFileAtomic(opts.Out, manifest, archiveEntries); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "created archive=%s backend=%s accounts=%d components=%d records=%d encrypted=%t excluded=%d\n",
		opts.Out, backend, len(accountKeys), len(archiveEntries), totalRecords, ring != nil, len(excluded))
	for _, item := range excluded {
		flagText := ""
		if item.Flag != "" {
			flagText = " (include with " + item.Flag + ")"
		}
		scope := item.Account
		if scope == "" {
			scope = "node"
		}
		fmt.Fprintf(stdout, "excluded component=%s account=%s reason=%s%s\n", item.Name, scope, item.Reason, flagText)
	}
	for _, unknown := range unknownNamespaces {
		fmt.Fprintf(stdout, "warning: unknown namespace=%s included in default state component\n", unknown)
	}
	for _, issue := range schemaIssues {
		fmt.Fprintf(stdout, "warning: state schema mismatch namespace=%s key=%s schema_version=%d supported=%d reason=%s (%v)\n",
			issue.Namespace, issue.Key, issue.SchemaVersion, issue.Supported, issue.Reason, issue.Err)
	}
	return nil
}

func namespaceFilterPrefix(sharedRedis bool, accountKey string) string {
	if sharedRedis {
		return accountKey + "/"
	}
	return ""
}
