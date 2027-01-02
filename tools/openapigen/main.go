package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	root := flag.String("root", ".", "repository root containing internal/database/model and internal/web/entity")
	outDir := flag.String("out", "frontend/src/generated", "output directory relative to root")
	flag.Parse()

	if err := run(*root, *outDir); err != nil {
		fmt.Fprintln(os.Stderr, "openapigen:", err)
		os.Exit(1)
	}
}

func run(root, outDir string) error {
	requests := []packageRequest{
		{
			Path: resolveRel(root, "internal/database/model"),
			StructAllow: setOf(
				"User",
				"Inbound",
				"FallbackParentInfo",
				"OutboundTraffics",
				"InboundClientIps",
				"ApiToken",
				"MasterRouting",
				"HistoryOfSeeders",
				"Setting",
				"Node",
				"ClientReverse",
				"WireguardDevice",
				"Client",
				"ClientRecord",
				"NodeTelemetry",
				"ClientInbound",
				"InboundFallback",
				"Host",
				"SubBalancer",
				"SubBalancerObservatory",
				"ClientTrafficWindow",
				"ClientChangeLog",
			),
			AliasAllow: setOf("Protocol"),
			Overrides: map[string][]walkOverride{
				"Inbound": {
					{Field: "Settings", Kind: KindAny},
					{Field: "StreamSettings", Kind: KindAny},
					{Field: "Sniffing", Kind: KindAny},
				},
				"Client": {
					{Field: "KeepAlive", Type: TypeRef{Kind: KindUnion, Variants: []TypeRef{{Kind: KindInt}, {Kind: KindString}}}},
				},
				"ClientRecord": {
					{Field: "KeepAlive", Type: TypeRef{Kind: KindUnion, Variants: []TypeRef{{Kind: KindInt}, {Kind: KindString}}}},
					{Field: "Reverse", Kind: KindAny},
				},
				"InboundClientIps": {
					{Field: "Ips", Kind: KindAny},
				},
				"Host": {
					{Field: "MuxParams", Kind: KindAny},
					{Field: "SockoptParams", Kind: KindAny},
				},
			},
		},
		{
			Path: resolveRel(root, "internal/web/entity"),
			StructAllow: setOf(
				"Msg",
				"AllSetting",
				"AllSettingView",
				"HostGroup",
				"HostRowRef",
				"PanelRestart",
			),
		},
		{
			Path: resolveRel(root, "internal/xray"),
			StructAllow: setOf(
				"ClientTraffic",
				"Traffic",
				"NodeOnlineObservation",
			),
			AliasAllow: setOf("OnlineAPISupport", "ProcessState"),
		},
		{
			Path: resolveRel(root, "internal/xray/geodata"),
			StructAllow: setOf(
				"GeoFile",
				"GeoCategory",
				"GeoEntry",
				"GeoCategoryPage",
				"GeoEntryPage",
			),
			AliasAllow: setOf("GeoKind"),
		},
		{
			Path:        resolveRel(root, "internal/web/runtime"),
			StructAllow: setOf("NodeSnapshotInboundRef", "NodeSnapshotAttachment", "NodeSnapshotStructure", "NodeInboundTraffic", "NodeClientTraffic", "NodeTrafficSnapshotV1", "RemoteInboundOption"),
			Overrides: map[string][]walkOverride{
				"NodeSnapshotStructure": {
					{
						Field: "Inbounds",
						Type: TypeRef{
							Kind: KindRef,
							Name: "nullable",
							Inner: &TypeRef{
								Kind:    KindArray,
								Element: &TypeRef{Kind: KindRef, Name: "Inbound"},
							},
						},
					},
				},
			},
		},
		{
			Path: resolveRel(root, "internal/util/rift"),
			StructAllow: setOf(
				"ImportResult",
				"RemoteRoutingConfig",
				"StandardRoutingConfig",
				"GroupedRoutingConfig",
				"GroupedGroupSpec",
				"GroupedRuleSpec",
				"RemoteDNSConfig",
				"RemoteDNSRule",
			),
		},
		{
			Path:        resolveRel(root, "internal/web/inboundsummary"),
			StructAllow: setOf("InboundSummaryRow", "InboundSummaryCounts", "InboundSummaryFallback", "InboundSummaryFallbackDefaults"),
		},
		{
			Path:        resolveRel(root, "internal/web/inbounddetails"),
			StructAllow: setOf("InboundBadgeClient", "InboundBadgePage"),
		},
		{
			Path: resolveRel(root, "internal/web/service"),
			StructAllow: setOf(
				"InboundOption",
				"InboundTagChangeCheck",
				"InboundMovePreview",
				"InboundMoveStatus",
				"HeldInbound",
				"InboundInfoPage",
				"TunnelEndpoint",
				"MixedProxyLinks",
				"MixedProxyAccount",
				"MixedProxyEndpoint",
				"MixedProxyLink",
				"NetworkInterfaceOption",
				"NetworkInterfacesResponse",
				"NetworkTrafficSelection",
				"Status",
				"HappLinkResult",
				"RiftLinkResult",
				"RiftRegenerateKeyResult",
				"RiftRegenerateAuthSecretResult",
				"RiftPreviewResult",
				"ClientSlim",
				"ClientNodeApplyResponse",
				"ClientNodeApplyOutcome",
				"ClientRenewalPreviewRequest",
				"ClientRenewalPreview",
				"ClientPageResponse",
				"ClientEmailSuggestions",
				"ClientSubLinkIdentity",
				"AttachCandidate",
				"AttachCandidatePage",
				"GroupClientPage",
				"GroupClientRow",
				"GroupClientSelection",
				"BulkDeleteResult",
				"BulkDeleteReport",
				"AttachSelectionResult",
				"DetachCandidate",
				"DetachCandidatePage",
				"DetachScopeSummary",
				"DetachSelectionResult",
				"BulkAdjustResult",
				"BulkAdjustReport",
				"BulkAttachResult",
				"BulkDetachResult",
				"BulkCreateResult",
				"BulkCreateReport",
				"BulkDeleteResult",
				"BulkDeleteReport",
				"BulkSetEnableResult",
				"BulkSetEnableReport",
				"BulkExternalLinksResult",
				"ExternalLinkInput",
				"ClientsSummary",
				"InboundTrafficSummary",
				"LogEntry",
				"NewUUIDResponse",
				"MLDSA65Response",
				"MLKEM768Response",
				"NodeMutationRequest",
				"NodeView",
				"NodeOverview",
				"NodeMasterView",
				"NodeFleetCounts",
				"NodePendingDeletesRequest",
				"NodePendingDeleteReasonCounts",
				"NodePendingDeletesSummary",
				"NodePendingDeleteItem",
				"NodePendingDeletesPage",
				"SharedRouting",
				"MasterRoutingAck",
				"ProbeResultUI",
				"RealityScanResult",
				"RealityWatchEntry",
				"RealityWatchEvent",
				"RealityWatchStatus",
				"GeodataTokenIssue",
				"AmneziaWGLogs",
				"PeerActivity",
				"HwidSlotStatus",
				"ClientUsageHistory",
				"ClientNodeUsage",
				"SubBalancerWithProblems",
				"SubBalancerProblem",
			),
			AliasAllow: setOf("ProcessState"),
		},
		{
			Path:        resolveRel(root, "internal/web/service/panel"),
			StructAllow: setOf("ApiTokenView", "PanelUpdateStatus", "Sponsor", "SponsorList"),
		},
		{
			Path:        resolveRel(root, "internal/web/controller"),
			StructAllow: setOf("TgBotCapabilities", "AttachJobStatus", "DetachJobStatus", "subscriptionPayload"),
		},
		{
			Path:        resolveRel(root, "internal/openvpn"),
			StructAllow: setOf("OpenVPNFinding", "OpenVPNPreflightReport"),
		},
		{
			Path:        resolveRel(root, "internal/amneziawg"),
			StructAllow: setOf("ServerSettings"),
		},
		{
			Path:        resolveRel(root, "internal/amneziawgkern"),
			StructAllow: setOf("Readiness", "Blocker"),
			AliasAllow:  setOf("BlockerCode"),
		},
		{
			Path:        resolveRel(root, "internal/tuic"),
			StructAllow: setOf("TuicServerSettings", "TuicClientSettings"),
		},
	}

	schemas, aliases, err := walkPackages(requests)
	if err != nil {
		return err
	}
	schemas = flattenEmbedded(schemas)

	if len(schemas) == 0 {
		return fmt.Errorf("no schemas produced; nothing to write")
	}

	target := filepath.Join(root, outDir)
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}

	zodBuf := &bytes.Buffer{}
	if err := emitZod(zodBuf, schemas, aliases); err != nil {
		return err
	}
	typesBuf := &bytes.Buffer{}
	if err := emitTypes(typesBuf, schemas, aliases); err != nil {
		return err
	}
	examplesBuf := &bytes.Buffer{}
	if err := emitExamples(examplesBuf, schemas, aliases); err != nil {
		return err
	}
	schemasBuf := &bytes.Buffer{}
	if err := emitJSONSchema(schemasBuf, schemas, aliases); err != nil {
		return err
	}

	if err := os.WriteFile(filepath.Join(target, "zod.ts"), zodBuf.Bytes(), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(target, "types.ts"), typesBuf.Bytes(), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(target, "examples.ts"), examplesBuf.Bytes(), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(target, "schemas.ts"), schemasBuf.Bytes(), 0o644); err != nil {
		return err
	}

	fmt.Printf("openapigen: wrote %d schemas to %s\n", len(schemas), target)
	return nil
}

func setOf(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}
