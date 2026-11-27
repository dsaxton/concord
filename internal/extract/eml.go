package extract

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
)

// mail adds a document for an email message, holding its headers and text and HTML body
// parts (including those of attached messages), then the documents in each attachment.
func (x *extraction) mail(in *input, member string, depth int) {
	r, err := in.open()
	if err != nil {
		x.docs = append(x.docs, Doc{Member: member, Err: err})
		return
	}
	defer r.Close()
	br := bufio.NewReader(io.LimitReader(r, maxText))
	if b, _ := br.Peek(len(bomUTF8)); bytes.Equal(b, bomUTF8) {
		br.Discard(len(bomUTF8))
	}
	m := &mailReader{x: x}
	err = m.message(br, 0)
	x.docs = append(x.docs, Doc{Member: member, Text: m.text.String(), Err: err})
	for _, a := range m.attachments {
		x.extract(&input{name: a.name, data: a.data}, x.child(member, a.name), depth+1)
	}
}

type attachment struct {
	name string
	data []byte
}

type mailReader struct {
	x           *extraction
	text        strings.Builder
	attachments []attachment
}

var wordDecoder = new(mime.WordDecoder)

func (m *mailReader) message(r io.Reader, depth int) error {
	msg, err := mail.ReadMessage(r)
	if err != nil {
		return err
	}
	for _, h := range []string{"From", "To", "Cc", "Subject"} {
		v := msg.Header.Get(h)
		if v == "" {
			continue
		}
		if d, err := wordDecoder.DecodeHeader(v); err == nil {
			v = d
		}
		m.text.WriteString(h + ": " + v + "\n")
	}
	m.text.WriteByte('\n')
	return m.part(textproto.MIMEHeader(msg.Header), msg.Body, depth)
}

// part handles one MIME part: multipart containers and attached messages are recursed
// into, parts with a file name are collected as attachments, and other text and HTML
// parts are added to the message text.
func (m *mailReader) part(h textproto.MIMEHeader, body io.Reader, depth int) error {
	if depth > maxDepth {
		return nil
	}
	mt, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		mt = "text/plain"
	}
	switch strings.ToLower(strings.TrimSpace(h.Get("Content-Transfer-Encoding"))) {
	case "base64":
		body = base64.NewDecoder(base64.StdEncoding, body)
	case "quoted-printable":
		body = quotedprintable.NewReader(body)
	}
	switch name := attachmentName(h, params); {
	case strings.HasPrefix(mt, "multipart/"):
		mr := multipart.NewReader(body, params["boundary"])
		for {
			p, err := mr.NextRawPart()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := m.part(p.Header, p, depth+1); err != nil {
				return err
			}
		}
	case mt == "message/rfc822":
		return m.message(body, depth+1)
	case name != "":
		data, err := m.x.take(body)
		switch {
		case errors.Is(err, errSkip):
			return nil
		case err != nil:
			return err
		}
		m.attachments = append(m.attachments, attachment{name, data})
		return nil
	case mt == "text/html":
		err = htmlText(body, &m.text)
	case strings.HasPrefix(mt, "text/"):
		var b []byte
		b, err = readCapped(body)
		m.text.WriteString(decode(b))
	}
	m.text.WriteByte('\n')
	return err
}

// attachmentName returns the file name of a MIME part that is an attachment, or "".
// Parts marked as attachments without a name are called "attachment".
func attachmentName(h textproto.MIMEHeader, ctParams map[string]string) string {
	disp, dparams, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	name := dparams["filename"]
	if name == "" {
		name = ctParams["name"]
	}
	if name == "" && disp == "attachment" {
		name = "attachment"
	}
	if d, err := wordDecoder.DecodeHeader(name); err == nil {
		name = d
	}
	return strings.NewReplacer("/", "_", `\`, "_").Replace(name)
}
