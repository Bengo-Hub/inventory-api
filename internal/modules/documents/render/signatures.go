package render

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/draw"
	"image/png"

	"github.com/go-pdf/fpdf"
)

// sigLineW is the width of a sign-off line (drawSigPair and drawSignatures use the same).
const sigLineW = 80.0

// Signature image box above a sign-off line. The signature sits on the line, like ink.
const (
	sigImgMaxH = 9.0
	sigImgMaxW = 48.0
)

// drawSignatures renders the Prepared By line, and the Approved By line ONLY when the document
// actually went through an approval (an approver was captured) — documents that never required
// approval don't show an empty "Approved By" slot. The approver's saved signature, when there is
// one, is drawn on the Approved By line.
func (p *painter) drawSignatures(d *PurchaseOrderDoc, sY float64) float64 {
	sigW := sigLineW
	p.drawSig(leftX, sY, sigW, "Prepared By", d.PreparedBy)
	if d.ApprovedBy != "" {
		p.drawSig(rightX-sigW, sY, sigW, "Approved By", d.ApprovedBy)
		p.drawSigImage(rightX-sigW, sY, sigW, d.ApprovedBySignature)
	}
	return sY
}

func (p *painter) drawSig(x, sY, sigW float64, role, name string) {
	p.setDraw(p.pal.navy)
	p.pdf.SetLineWidth(0.5)
	p.pdf.Line(x, sY, x+sigW, sY)
	label := role + " — "
	p.pdf.SetFont("Helvetica", "", 9)
	p.setText(p.pal.grey)
	p.pdf.SetXY(x, sY+1.5)
	p.pdf.CellFormat(0, 4, p.tr(label), "", 0, "L", false, 0, "")
	if name != "" {
		w := p.pdf.GetStringWidth(p.tr(label))
		p.pdf.SetFont("Helvetica", "B", 9.6)
		p.setText(p.pal.navy)
		p.pdf.SetXY(x+w, sY+1.5)
		p.pdf.CellFormat(0, 4, p.tr(name), "", 0, "L", false, 0, "")
	}
}

// drawSigImage draws a signature PNG sitting on the line at sY, left-aligned with a small inset
// and scaled into the signature box keeping its proportions. Anything that is not a readable PNG
// is skipped (the line stays blank) and never fails the document.
func (p *painter) drawSigImage(x, sY, sigW float64, sig []byte) {
	img := normalizeSignaturePNG(sig)
	if img == nil || !p.pdf.Ok() {
		return
	}
	sum := sha256.Sum256(img)
	name := "sig-" + hex.EncodeToString(sum[:8])
	opts := fpdf.ImageOptions{ImageType: "PNG"}
	info := p.pdf.RegisterImageOptionsReader(name, opts, bytes.NewReader(img))
	if !p.pdf.Ok() {
		// A PNG fpdf cannot read must not take the whole document down with it.
		p.pdf.ClearError()
		return
	}
	if info == nil || info.Width() <= 0 || info.Height() <= 0 {
		return
	}
	maxW := sigImgMaxW
	if sigW-4 < maxW {
		maxW = sigW - 4
	}
	h := sigImgMaxH
	w := h * info.Width() / info.Height()
	if w > maxW {
		w = maxW
		h = w * info.Height() / info.Width()
	}
	p.pdf.ImageOptions(name, x+2, sY-h-0.4, w, h, false, opts, 0, "")
	if !p.pdf.Ok() {
		p.pdf.ClearError()
	}
}

// normalizeSignaturePNG re-encodes a signature as an 8-bit, non-interlaced RGBA PNG, the form
// fpdf reads reliably (it rejects 16-bit and interlaced PNGs), keeping the transparency. nil when
// the input is not a PNG.
func normalizeSignaturePNG(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	src, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		return nil
	}
	bounds := src.Bounds()
	if bounds.Dx() <= 0 || bounds.Dy() <= 0 {
		return nil
	}
	dst := image.NewNRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	draw.Draw(dst, dst.Bounds(), src, bounds.Min, draw.Src)
	var out bytes.Buffer
	if err := png.Encode(&out, dst); err != nil {
		return nil
	}
	return out.Bytes()
}
