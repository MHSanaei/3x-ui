// Package wirecodec holds the shared envelope codec for node-to-node config
// transport: zstd (de)compression, SHA-256 integrity hashing, and the header /
// capability constants both the panel (sender) and node (receiver) agree on.
package wirecodec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"mime"
	"runtime"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	// MaxDecodedConfigBytes is the default node request envelope limit.
	MaxDecodedConfigBytes = 8 << 20
	// ConfigLimitHeader advertises the receiver's decoded limit in bytes.
	ConfigLimitHeader = "X-3x-Config-Max-Decoded"
	// ConfigTooLargeCode identifies a request that exceeds the envelope limit.
	ConfigTooLargeCode = "CONFIG_TOO_LARGE"
	// DepletionDesiredStatePendingCode marks a strict cutoff rejected while desired disables are pending.
	DepletionDesiredStatePendingCode = "DEPLETION_DESIRED_STATE_PENDING"
	// DepletionReceiverBusyCode marks a remote depletion rejected because the receiver is busy.
	DepletionReceiverBusyCode = "DEPLETION_RECEIVER_BUSY"
	// SnapshotPartStaleCode marks a snapshot structure part that no longer matches its manifest token.
	SnapshotPartStaleCode = "SNAPSHOT_PART_STALE"
	// StageTooLargeCode marks a staged inbound transfer exceeding negotiated bounds.
	StageTooLargeCode = "STAGE_TOO_LARGE"
	// StageBusyCode marks a staged inbound transfer rejected due to concurrency or spool budget.
	StageBusyCode = "STAGE_BUSY"
	// StageDisabledCode marks a receiver whose operator has not enabled staged sync.
	StageDisabledCode = "STAGE_DISABLED"
	// StageStaleCode marks a staged inbound handle or baseline that is no longer valid.
	StageStaleCode = "STAGE_STALE"
	// StageIntegrityFailedCode marks a chunk or full-payload integrity or ordering mismatch.
	StageIntegrityFailedCode = "STAGE_INTEGRITY_FAILED"
	// StageInvalidRequestCode marks a malformed staged inbound request.
	StageInvalidRequestCode = "STAGE_INVALID_REQUEST"

	// HashHeader carries the lowercase-hex SHA-256 of the (uncompressed) body.
	HashHeader = "X-Config-Sha256"
	// SnapshotPartTokenHeader echoes the verified part token on a split snapshot part response.
	SnapshotPartTokenHeader = "X-3x-Snapshot-Part-Token"
	// CapsHeader is set by a node on its API responses to advertise support.
	CapsHeader = "X-3x-Node-Caps"
	// MasterPushHeader marks a request as a master's push, whatever its token scope.
	MasterPushHeader = "X-3x-Master-Push"
	// MasterGuidHeader identifies the pushing master panel's stable panelGuid.
	MasterGuidHeader = "X-3x-Master-Guid"
	// EncodingZstd is the Content-Encoding value for a zstd-compressed body.
	EncodingZstd = "zstd"
	// MediaTypeProtobuf is the Content-Type / Accept value for negotiated Protobuf bodies.
	MediaTypeProtobuf = "application/x-protobuf"
	// CapZstd is the capability token advertised in CapsHeader.
	CapZstd = "zstd"
	// CapProtobuf marks a node that accepts and emits negotiated Protobuf payloads.
	CapProtobuf = "protobuf-v1"
	// CapAmneziaWGKernel marks a node that honours an AmneziaWG inbound's
	// kernelMode; an older node drops the flag and serves it embedded.
	CapAmneziaWGKernel = "awg-kernel"
	// CapPreserveClientTraffic marks a node that supports inbound-only scheduled resets.
	CapPreserveClientTraffic = "preserve-client-traffic"
	// CapWireguardDevices marks a node that serves a WireGuard client's extra devices;
	// an older node ignores them and keeps only the client's first peer.
	CapWireguardDevices = "wg-devices"
	// CapTrafficSnapshot marks a node that serves revisioned traffic snapshots.
	CapTrafficSnapshot = "traffic-snapshot-v1"
	// CapTrafficSnapshotStructureParts marks a node that serves split snapshot structure parts.
	CapTrafficSnapshotStructureParts = "traffic-snapshot-structure-parts-v1"
	CapClientDeleteOutcome           = "client-delete-outcome-v1"
	CapDepletionCutoff               = "depletion-cutoff-v1"
	CapBoundClientDelete             = "bound-client-delete-v1"
	CapConditionalReplicaRetire      = "conditional-replica-retire-v1"
	CapScopedInboundRemark           = "scoped-inbound-remark-v1"
	// CapMasterRouting: the node takes a master's routing rules at xray/masterRouting.
	CapMasterRouting = "master-routing-v1"
	// CapInboundConfigStage marks a node supporting bounded staged inbound pushes beyond the single-request limit.
	CapInboundConfigStage = "inbound-config-stage-v1"
	// NodeCaps contains capabilities advertised even when large inbound synchronization is off.
	NodeCaps = CapZstd + "," + CapAmneziaWGKernel + "," + CapPreserveClientTraffic + "," + CapWireguardDevices + "," + CapTrafficSnapshot + "," + CapTrafficSnapshotStructureParts + "," + CapClientDeleteOutcome + "," + CapBoundClientDelete + "," + CapConditionalReplicaRetire + "," + CapScopedInboundRemark + "," + CapDepletionCutoff + "," + CapMasterRouting + "," + CapProtobuf

	// Bounded staged inbound reconciliation limits shared by sender and receiver.
	StageCodecVersion       = 1
	StageMaxTotalBytes      = 64 << 20  // 64 MiB serialized InboundConfigPushRequest
	StageMaxChunkBytes      = 2 << 20   // 2 MiB raw chunk data per request
	StageMaxChunks          = 64        // max sequential chunks per stage
	StageMaxMemberships     = 65536     // max client/peer memberships per staged inbound
	StageMaxActivePerSender = 1         // active stages per authenticated sender credential
	StageMaxActiveGlobal    = 2         // active stages globally per receiver
	StageMaxSpoolBytes      = 128 << 20 // total reserved spool bytes across active stages
	StageTTLSeconds         = 120       // absolute stage TTL in seconds (2 minutes)
	StageMaxMetadataBytes   = 1 << 20   // 1 MiB combined non-roster staged JSON bytes
	StageMaxNonRosterTokens = 16384     // max combined JSON tokens in non-roster settings, streamSettings, and sniffing
	StageMaxClientTokens    = 128       // max JSON tokens per staged VLESS client object

	// MaxDeleteFenceEmails bounds a scoped reconcile proof on both peers.
	MaxDeleteFenceEmails = 64

	// MaxMovePeerDecodedBytes bounds in-memory decompression to defuse a zstd bomb from
	// an (authenticated) node-API caller.
	MaxMovePeerDecodedBytes = 16 << 20
	maxDecodeBytes          = MaxMovePeerDecodedBytes

	// Node requests reuse a small history and keep a fixed upper bound on
	// retained encoder workspaces, even on a master with many CPUs.
	encoderWindow     = 1 << 20
	maxEncoderWorkers = 4
)

// EncodeAll/DecodeAll on these shared instances are safe for concurrent use.
var (
	zstdEncoder, encoderWorkers = newEncoder(runtime.GOMAXPROCS(0))
	encoderSlots                = make(chan struct{}, encoderWorkers)
	decoderWorkers              = runtime.GOMAXPROCS(0)
	zstdDecoder, _              = zstd.NewReader(nil, zstd.WithDecoderMaxMemory(maxDecodeBytes),
		zstd.WithDecodeAllCapLimit(true), zstd.WithDecoderConcurrency(decoderWorkers))
	// decodeSlots keeps callers waiting for a decoder worker from each holding an output buffer.
	decodeSlots = make(chan struct{}, decoderWorkers)
	// ErrDecodedTooLarge reports that the decoded body exceeds the requested limit.
	ErrDecodedTooLarge = errors.New("wirecodec: decompressed body exceeds limit")
)

// newEncoder builds the envelope encoder for a host with cpus CPUs and reports
// how many workspaces it pools; they are never freed, hence the cap (#7274).
func newEncoder(cpus int) (*zstd.Encoder, int) {
	workers := min(maxEncoderWorkers, cpus)
	enc, _ := zstd.NewWriter(nil, zstd.WithWindowSize(encoderWindow),
		zstd.WithEncoderConcurrency(workers), zstd.WithLowerEncoderMem(true))
	return enc, workers
}

// Compress zstd-compresses b.
func Compress(b []byte) []byte {
	out, _ := CompressContext(context.Background(), b)
	return out
}

// CompressContext lets a caller cancel while waiting for an encoder. Once
// EncodeAll starts it runs synchronously.
func CompressContext(ctx context.Context, b []byte) ([]byte, error) {
	select {
	case encoderSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-encoderSlots }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return zstdEncoder.EncodeAll(b, nil), nil
}

// Decompress zstd-decompresses src, rejecting output larger than maxOut (and any
// input that would blow the in-memory bomb ceiling).
func Decompress(src []byte, maxOut int) ([]byte, error) {
	if maxOut <= 0 || maxOut > maxDecodeBytes {
		maxOut = maxDecodeBytes
	}
	var header zstd.Header
	if err := header.Decode(src); err != nil {
		return nil, err
	}
	// The output buffer is sized once, from the first frame (Compress writes a single
	// frame): letting it grow per frame copied all output so far for every extra frame.
	size := maxOut
	if header.HasFCS {
		if header.FrameContentSize > uint64(maxOut) {
			return nil, ErrDecodedTooLarge
		}
		size = int(header.FrameContentSize)
	}
	decodeSlots <- struct{}{}
	defer func() { <-decodeSlots }()
	out, err := zstdDecoder.DecodeAll(src, make([]byte, 0, size))
	if errors.Is(err, zstd.ErrDecoderSizeExceeded) {
		return nil, ErrDecodedTooLarge
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Sha256Hex returns the lowercase-hex SHA-256 of b.
func Sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// IsProtobufMediaType reports whether header names application/x-protobuf.
func IsProtobufMediaType(header string) bool {
	if header == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(header)
	return err == nil && strings.EqualFold(mediaType, MediaTypeProtobuf)
}

// AcceptsProtobuf reports whether an Accept header explicitly requests application/x-protobuf.
// Wildcards like */* are rejected so browsers and legacy clients stay on JSON.
func AcceptsProtobuf(accept string) bool {
	for part := range strings.SplitSeq(accept, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		mediaType, params, err := mime.ParseMediaType(part)
		if err != nil || !strings.EqualFold(mediaType, MediaTypeProtobuf) {
			continue
		}
		if rawQ, hasQ := params["q"]; hasQ {
			q, qerr := strconv.ParseFloat(strings.TrimSpace(rawQ), 64)
			if qerr != nil || math.IsNaN(q) || q <= 0 || q > 1 {
				return false
			}
		}
		return true
	}
	return false
}
