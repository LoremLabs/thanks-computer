package server

import (
	"context"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"

	"github.com/loremlabs/thanks-computer/chassis/event"
	"github.com/loremlabs/thanks-computer/chassis/operation"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/uploads"
)

// txco://upload/open: a stack's web rule opening the link of an upload an
// irc client made (chassis/uploads; --irc-uploads). The rule passes the
// token, or the request's path, whose last segment is the token:
//
//	WHEN @src == "http" && @web.req.url.path =~ /^\/i\/[a-z2-7]{26}$/
//	  EXEC "txco://upload/open" WITH path = @web.req.url.path, into = "._upload"
//
// and answers with what it gets: {url}, where the bytes are for a few
// minutes, to redirect to; or {gone: true}, an upload whose link has run
// out or been deleted, or none at all, which look the same. The token and
// the URL are both noted as issued secrets, so no trace record written
// after the op holds either (processor.NoteIssuedSecret); the request's
// own first record keeps its path, as any access log does.

type uploadDeps struct {
	up  *uploads.Uploads
	log *zap.Logger
}

func uploadErr(into, code, msg string) event.Payload {
	raw, _ := sjson.Set(`{}`, into+".error.code", code)
	raw, _ = sjson.Set(raw, into+".error.message", msg)
	return event.Payload{Raw: raw, Type: event.JSON}
}

func uploadOpen(ctx context.Context, d uploadDeps, _ []byte) (event.Payload, error) {
	meta := []byte(operation.MetaFromContext(ctx))
	into := intoPath(meta, "_upload")
	tenant := processor.TenantScope(ctx)
	switch {
	case tenant == "":
		return uploadErr(into, "txco_upload_no_tenant", "no tenant in request scope"), nil
	case d.up == nil:
		return uploadErr(into, "txco_upload_disabled", "nothing is uploaded through this node (--irc-uploads)"), nil
	}
	arg := gjson.GetBytes(meta, "token").String()
	if arg == "" {
		arg = gjson.GetBytes(meta, "path").String()
	}
	gone := func() (event.Payload, error) {
		raw, _ := sjson.Set(`{}`, into+".gone", true)
		return event.Payload{Raw: raw, Type: event.JSON}, nil
	}
	tok, ok := uploads.TokenOf(arg)
	if !ok {
		return gone()
	}
	processor.NoteIssuedSecret(ctx, tok)
	url, found, err := d.up.Open(ctx, tenant, tok)
	if err != nil {
		d.log.Warn("upload: opening a link", zap.String("tenant", tenant), zap.Error(err))
		return uploadErr(into, "txco_upload_unavailable", "not opened; try again"), nil
	}
	if !found {
		return gone()
	}
	processor.NoteIssuedSecret(ctx, url)
	raw, _ := sjson.Set(`{}`, into+".url", url)
	return event.Payload{Raw: raw, Type: event.JSON}, nil
}
