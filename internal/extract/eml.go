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
	"os"
	"strings"
)

// EML extracts the headers and text body of an email message.
func EML(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	br := bufio.NewReader(io.LimitReader(f, maxText))
	if b, _ := br.Peek(len(bomUTF8)); bytes.Equal(b, bomUTF8) {
		br.Discard(len(bomUTF8))
	}
	var sb strings.Builder
	err = message(br, &sb, 0)
	return sb.String(), err
}

const maxMIMEDepth = 10

func message(r io.Reader, sb *strings.Builder, depth int) error {
	msg, err := mail.ReadMessage(r)
	if err != nil {
		return err
	}
	dec := new(mime.WordDecoder)
	for _, h := range []string{"From", "To", "Cc", "Subject"} {
		v := msg.Header.Get(h)
		if v == "" {
			continue
		}
		if d, err := dec.DecodeHeader(v); err == nil {
			v = d
		}
		sb.WriteString(h + ": " + v + "\n")
	}
	sb.WriteByte('\n')
	return mimePart(textproto.MIMEHeader(msg.Header), msg.Body, sb, depth)
}

// mimePart writes the text of a MIME part, recursing into multipart and attached
// messages. Parts that are neither text nor containers are skipped.
func mimePart(h textproto.MIMEHeader, body io.Reader, sb *strings.Builder, depth int) error {
	if depth > maxMIMEDepth {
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
	switch {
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
			if err := mimePart(p.Header, p, sb, depth+1); err != nil {
				return err
			}
		}
	case mt == "message/rfc822":
		return message(body, sb, depth+1)
	case mt == "text/html":
		err = htmlText(body, sb)
	case strings.HasPrefix(mt, "text/"):
		var b []byte
		b, err = readCapped(body)
		sb.WriteString(decode(b))
	}
	sb.WriteByte('\n')
	return err
}
