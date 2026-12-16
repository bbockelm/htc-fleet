package api

import (
	"strings"
	"testing"
	"time"
)

func TestApprovedKeys(t *testing.T) {
	now := time.Now()
	a, b := strings.Repeat("A", 43), strings.Repeat("B", 42)+"A"
	good := func() *ApprovedKeys {
		return &ApprovedKeys{Group: "Lab 120", Source: "Jamf inventory", Profile: "lab-mac", Expires: now.Add(time.Hour),
			Keys: []ApprovedKey{{Thumbprint: a, Serial: "X1"}, {Thumbprint: b}}}
	}
	if err := good().Validate(now); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*ApprovedKeys){
		"no group":          func(k *ApprovedKeys) { k.Group = "" },
		"no source":         func(k *ApprovedKeys) { k.Source = "" },
		"no profile":        func(k *ApprovedKeys) { k.Profile = "" },
		"expired":           func(k *ApprovedKeys) { k.Expires = now },
		"never expires":     func(k *ApprovedKeys) { k.Expires = now.Add(MaxApprovalLifetime + time.Second) },
		"no keys":           func(k *ApprovedKeys) { k.Keys = nil },
		"short thumbprint":  func(k *ApprovedKeys) { k.Keys[0].Thumbprint = "AAAA" },
		"other spelling":    func(k *ApprovedKeys) { k.Keys[0].Thumbprint = strings.Repeat("A", 42) + "B" },
		"repeated key":      func(k *ApprovedKeys) { k.Keys[1].Thumbprint = a },
		"repeated computer": func(k *ApprovedKeys) { k.Keys[1].Serial = "X1" },
	} {
		k := good()
		change(k)
		if k.Validate(now) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	k := good().Keys
	if !k[0].Admits(a, Machine{Serial: "X1"}) || !k[1].Admits(b, Machine{Serial: "anything"}) {
		t.Error("an approved host is not let in")
	}
	if k[0].Admits(a, Machine{Serial: "X2"}) || k[0].Admits(a, Machine{}) || k[0].Admits(b, Machine{Serial: "X1"}) {
		t.Error("a host is let in that was not approved")
	}
	named := ApprovedKey{Thumbprint: a, Hostname: "lab1.example.org"}
	if !named.Admits(a, Machine{Hostname: "Lab1.example.org"}) || named.Admits(a, Machine{Hostname: "lab2.example.org"}) || named.Admits(a, Machine{}) {
		t.Error("the hostname is not compared")
	}
}
