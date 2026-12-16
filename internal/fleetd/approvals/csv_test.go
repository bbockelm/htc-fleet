package approvals

import (
	"errors"
	"strings"
	"testing"
)

const (
	thumbA = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	thumbB = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBA"
)

func TestParse(t *testing.T) {
	keys, unused, err := Parse([]byte("\xef\xbb\xbfSerial Number;Fingerprint;Host_Name;Owner\r\n" +
		"C02X1;" + thumbA + ";lab-1.example.edu;Ann\r\n;;;\r\n" +
		`"C02X2";` + thumbB + ";;\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0].Serial != "C02X1" || keys[0].Hostname != "lab-1.example.edu" || keys[1].Thumbprint != thumbB ||
		len(unused) != 1 || unused[0] != "Owner" {
		t.Errorf("%+v %v", keys, unused)
	}

	for text, want := range map[string]string{
		"":                              "no machines",
		"serial\nX":                     "line 1: no column is called thumbprint",
		thumbA + "\n":                   "line 1: it must name the columns",
		"thumbprint\n" + thumbA + "x\n": "line 2: the thumbprint has 44 characters",
		"thumbprint\n" + strings.Repeat("ab", 32):                 "line 2: this is the key's SHA-256",
		"thumbprint,serial\n" + thumbA + ",X\n" + thumbB + ",X\n": "line 3: the serial number is the same as on line 2",
		"thumbprint,label\n" + thumbA + ",\"a\tb\"\n":             "line 2: the label has characters that cannot be shown",
		"thumbprint,serial\n" + thumbA + "\n":                     "line 2: it has more or fewer columns",
		"thumbprint,Serial No.\n" + thumbA + ",C02X\n":            "line 1: the column “Serial No.” is not one of",
		"thumbprint,Serial #\n" + thumbA + ",C02X\n":              "line 1: the column “Serial #”",
		"thumbprint,Asset Serial\n" + thumbA + ",C02X\n":          "line 1: the column “Asset Serial”",
		"thumbprint,DNS host\n" + thumbA + ",lab\n":               "line 1: the column “DNS host”",
		"thumbprint,serial number;hostname\n" + thumbA + ",C;l\n": "line 1: the column “serial number;hostname”",
	} {
		_, _, err := Parse([]byte(text))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", text, err, want)
		}
		if strings.HasPrefix(want, "line") && !errors.As(err, new(*LineError)) {
			t.Errorf("%q: %T", text, err)
		}
	}
}
