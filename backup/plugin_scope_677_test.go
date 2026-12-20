package backup

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestPluginScopeComponentValidationAndNamespaceScope677(t *testing.T) {
	ctx := context.Background()
	if !ValidPluginScopeNamespace("@cluster") || !ValidPluginScopeNamespace("@cluster/scheduler") ||
		!ValidPluginScopeNamespace("@node/node-a/plugin/x") {
		t.Fatal("valid plugin-scope namespaces rejected")
	}
	for _, ns := range []string{"", "@clusterx", "@node/", "@node//plugin", "@node/node-a", "@node/../x", "default/onebot/10001/fsm"} {
		if ValidPluginScopeNamespace(ns) {
			t.Errorf("invalid plugin-scope namespace %q accepted", ns)
		}
	}

	// Component manifest validation: KindPluginScope requires state payload format,
	// empty account and scope backup:plugin-state.
	baseManifest := Manifest{
		Format: Format, SchemaVersion: SchemaVersion,
		Source: SourceInfo{Backend: "file", StateFormat: "state/v1"},
	}
	validComp := Component{
		ID: "node/plugin-scope", Name: "plugin-scope", Kind: KindPluginScope,
		Format: StatePayloadFormat, Records: 0, SHA256: strings.Repeat("0", 64),
	}
	badAccount := validComp
	badAccount.Account = "default/onebot/10001"
	if err := badAccount.Validate(baseManifest); !errors.Is(err, ErrInvalidComponent) {
		t.Fatalf("plugin-scope component with account err = %v, want ErrInvalidComponent", err)
	}
	badFormat := validComp
	badFormat.Format = MediaPayloadFormat
	if err := badFormat.Validate(baseManifest); !errors.Is(err, ErrInvalidComponent) {
		t.Fatalf("plugin-scope component with media format err = %v, want ErrInvalidComponent", err)
	}
	encManifest := baseManifest
	encManifest.Encryption = EncryptionSummary{Enabled: true, Algorithm: EncryptionAlgorithm}
	badScope := validComp
	badScope.Encryption = &ComponentEncryption{Algorithm: EncryptionAlgorithm, Scope: "backup:default/onebot/10001"}
	if err := badScope.Validate(encManifest); !errors.Is(err, ErrScopeViolation) {
		t.Fatalf("plugin-scope component wrong encryption scope err = %v, want ErrScopeViolation", err)
	}
	goodScope := validComp
	goodScope.Encryption = &ComponentEncryption{Algorithm: EncryptionAlgorithm, Scope: PluginScopeScope()}
	if err := goodScope.Validate(encManifest); err != nil {
		t.Fatalf("plugin-scope component valid scope rejected: %v", err)
	}

	// Archive decode/verify rejects plugin-scope component records whose namespace
	// is outside @node/<id>/@cluster scope.
	var payload bytes.Buffer
	if err := EncodeStateRecords(ctx, &payload, PluginScopeScope(), nil, []StateRecord{
		{Namespace: "default/onebot/10001/fsm", Key: "k", Value: []byte("v")},
	}); err != nil {
		t.Fatal(err)
	}
	comp := Component{
		ID: "node/plugin-scope", Name: "plugin-scope", Kind: KindPluginScope,
		Format: StatePayloadFormat, Records: 1,
	}
	var archive bytes.Buffer
	if err := WriteArchive(&archive, baseManifest, []ArchiveEntry{{Component: comp, Data: payload.Bytes()}}); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	if _, err := VerifyReader(bytes.NewReader(archive.Bytes()), VerifyOptions{}); !errors.Is(err, ErrScopeViolation) {
		t.Fatalf("verify forged plugin-scope namespace err = %v, want ErrScopeViolation", err)
	}
}
