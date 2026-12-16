package imap

import (
	"fmt"
	"strings"
	"testing"
)

func exampleMessage(filename, body string) []byte {
	return []byte("From: Sender <sender@example.test>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=outer\r\n\r\n--outer\r\nContent-Type: text/plain\r\n\r\nhello\r\n--outer\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=\"" + filename + "\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" + body + "\r\n--outer--\r\n")
}
func TestMIMEAttachmentDecodingAndLimits(t *testing.T) {
	data := exampleMessage("data.csv", "YSwxCg==")
	files, senders, err := parseMessage(data, 1<<20, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name != "data.csv" || string(files[0].Data) != "a,1\n" || len(senders) != 1 {
		t.Fatalf("附件解析不一致: %+v %v", files, senders)
	}
	for _, name := range []string{"../escape", "sub/file.csv", `sub\file.csv`, ".hidden"} {
		if _, _, err := parseMessage(exampleMessage(name, "YQ=="), 1<<20, 2); err == nil {
			t.Fatalf("接受危险附件名 %q", name)
		}
	}
	if _, _, err := parseMessage(data, 8, 2); err == nil {
		t.Fatal("未限制邮件大小")
	}
	if _, _, err := parseMessage(data, 1<<20, 0); err == nil {
		t.Fatal("未限制附件数量")
	}
	if _, _, err := parseMessage(exampleMessage("broken.bin", "invalid!!"), 1<<20, 2); err == nil {
		t.Fatal("未拒绝非法编码")
	}
}
func TestNestedMIMEAndSenderPolicy(t *testing.T) {
	message := strings.Join([]string{
		"From: sender@example.test", "Content-Type: multipart/mixed; boundary=top", "",
		"--top", "Content-Type: multipart/mixed; boundary=nested", "",
		"--nested", "Content-Type: text/plain", "Content-Disposition: attachment; filename=report.txt", "Content-Transfer-Encoding: quoted-printable", "", "a=3Db",
		"--nested--", "--top--", "",
	}, "\r\n")
	files, senders, err := parseMessage([]byte(message), 1<<20, 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || string(files[0].Data) != "a=b" {
		t.Fatalf("嵌套 MIME 不一致: %+v", files)
	}
	if !senderAllowed("Sender <sender@example.test>", senders) || senderAllowed("other@example.test", senders) || senderAllowed("sender@example.test", []string{"sender@example.test", "other@example.test"}) {
		t.Fatal("发件人过滤错误")
	}
	for i := 0; i < 10; i++ {
		message = fmt.Sprintf("From: sender@example.test\r\nContent-Type: multipart/mixed; boundary=x%d\r\n\r\n--x%d\r\n%s\r\n--x%d--\r\n", i, i, message, i)
	}
	if _, _, err := parseMessage([]byte(message), 1<<20, 100); err == nil {
		t.Fatal("未限制 MIME 嵌套深度")
	}
}
