package controller

import (
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

const maxSmallProtoBodyBytes = 1 << 20 // 1 MiB

var errProtoBodyTooLarge = errors.New("protobuf request body exceeds size limit")

// wantsProtobufResponse restricts Protobuf output to authenticated API/mTLS
// peers that explicitly request application/x-protobuf (never browser sessions).
func wantsProtobufResponse(c *gin.Context) bool {
	return c.GetBool("api_authed") && wirecodec.AcceptsProtobuf(c.GetHeader("Accept"))
}

// isProtobufRequest restricts Protobuf input to authenticated API/mTLS peers
// that explicitly frame their body as application/x-protobuf.
func isProtobufRequest(c *gin.Context) bool {
	return c.GetBool("api_authed") && wirecodec.IsProtobufMediaType(c.GetHeader("Content-Type"))
}

func writeProtoEnvelope(c *gin.Context, status int, env *nodepb.Envelope) {
	wire, err := wirecodec.MarshalProtobuf(env)
	if err != nil {
		_ = c.Error(err)
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	c.Writer.Header().Add("Vary", "Accept")
	c.Data(status, wirecodec.MediaTypeProtobuf, wire)
}

func readProtoBody(c *gin.Context, limit int64, dst proto.Message, precheck func([]byte) error) error {
	if c.Request == nil || c.Request.Body == nil {
		return io.ErrUnexpectedEOF
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, limit+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > limit {
		return errProtoBodyTooLarge
	}
	if precheck != nil {
		if err := precheck(raw); err != nil {
			return err
		}
	}
	return (proto.UnmarshalOptions{RecursionLimit: 32}).Unmarshal(raw, dst)
}

// writeNodeMsgObj emits JSON by default with zero Protobuf overhead, and builds
// a typed Protobuf envelope only when the authenticated peer negotiated it.
func writeNodeMsgObj(c *gin.Context, msg string, obj any, err error, buildObj func() *nodepb.Envelope) {
	if !wantsProtobufResponse(c) {
		jsonMsgObj(c, msg, obj, err)
		return
	}
	success, outMsg := formatMsgEnvelope(c, msg, err)
	var env *nodepb.Envelope
	if buildObj != nil {
		env = buildObj()
	}
	if env == nil {
		env = &nodepb.Envelope{}
	}
	env.Success = success
	env.Msg = outMsg
	writeProtoEnvelope(c, http.StatusOK, env)
}

func writeNodeObj(c *gin.Context, obj any, err error, buildObj func() *nodepb.Envelope) {
	writeNodeMsgObj(c, "", obj, err, buildObj)
}

func clientNodeApplyToProto(r *service.ClientNodeApplyResponse) *nodepb.ClientNodeApplyResponse {
	if r == nil {
		return nil
	}
	out := &nodepb.ClientNodeApplyResponse{
		DeletePendingReason: r.DeletePendingReason,
		NodePending:         r.NodePending,
	}
	if r.DeleteOutcome != "" {
		v := r.DeleteOutcome
		out.DeleteOutcome = &v
	}
	if len(r.NodeResults) > 0 {
		out.NodeResults = make([]*nodepb.ClientNodeApplyOutcome, len(r.NodeResults))
		for i, nr := range r.NodeResults {
			out.NodeResults[i] = &nodepb.ClientNodeApplyOutcome{
				NodeId: int64(nr.NodeID),
				Status: nr.Status,
				Reason: nr.Reason,
			}
		}
	}
	return out
}

func clientNodeApplyEnvelope(r *service.ClientNodeApplyResponse) *nodepb.Envelope {
	if r == nil {
		return &nodepb.Envelope{}
	}
	return &nodepb.Envelope{
		Obj: &nodepb.Envelope_ClientApply{
			ClientApply: clientNodeApplyToProto(r),
		},
	}
}

func clientCreateFromProto(pb *nodepb.ClientCreateRequest) service.ClientCreatePayload {
	var payload service.ClientCreatePayload
	if pb == nil {
		return payload
	}
	client, limitHwid, _ := runtime.ClientFromProto(pb.Client)
	// Match ClientCreatePayload.UnmarshalJSON: omitted enable defaults to true.
	if pb.Client == nil || pb.Client.Enable == nil {
		client.Enable = true
	}
	payload.Client = client
	payload.LimitHwid = limitHwid
	payload.InboundIds = runtime.Int64sToInts(pb.InboundIds)
	payload.SubIDPrefix = pb.SubIdPrefix
	if pb.Traffic != nil {
		payload.Traffic = &service.ClientPortableTraffic{
			Up:           pb.Traffic.Up,
			Down:         pb.Traffic.Down,
			ResetCount:   int(pb.Traffic.ResetCount),
			LastOnline:   pb.Traffic.LastOnline,
			LastSubFetch: pb.Traffic.LastSubFetch,
		}
	}
	return payload
}
