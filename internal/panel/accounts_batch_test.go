package panel

import (
	"strings"
	"testing"
)

const fakeJWT = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJwdS0wMWEyNWVhOCIsImV4cCI6MTc5OTk5OTk5OX0.abcdefghijklmnopqrstuvwxyz012345"

func TestParseImportItemsSingleToken(t *testing.T) {
	items, err := parseImportItems(fakeJWT)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(items) != 1 || items[0].Kind != "token" {
		t.Fatalf("got %+v", items)
	}
	if !strings.Contains(string(items[0].body), "access_token") {
		t.Fatalf("body 没包装成 JSON: %s", items[0].body)
	}
}

func TestParseImportItemsJSONObjectAndArray(t *testing.T) {
	one := `{"access_token":"` + fakeJWT + `","refresh_token":"r1"}`
	items, _ := parseImportItems(one)
	if len(items) != 1 || items[0].Kind != "json" {
		t.Fatalf("单对象: %+v", items)
	}

	// 多行格式化的单个对象也要认（整段 json.Valid）。
	pretty := "{\n  \"access_token\": \"" + fakeJWT + "\"\n}"
	items, _ = parseImportItems(pretty)
	if len(items) != 1 || items[0].Kind != "json" {
		t.Fatalf("多行对象: %+v", items)
	}

	arr := `[{"access_token":"` + fakeJWT + `"},{"access_token":"` + fakeJWT + `x"}]`
	items, _ = parseImportItems(arr)
	if len(items) != 2 || items[1].Kind != "json" {
		t.Fatalf("数组: %+v", items)
	}
}

func TestParseImportItemsCSV(t *testing.T) {
	items, _ := parseImportItems("8357470," + fakeJWT + ",rt-1")
	if len(items) != 1 || items[0].Kind != "csv" {
		t.Fatalf("csv: %+v", items)
	}
	body := string(items[0].body)
	for _, want := range []string{`"uid":"8357470"`, `"access_token"`, `"refresh_token":"rt-1"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("csv body 缺 %s: %s", want, body)
		}
	}

	// 无 uid 的两列：access,refresh
	items, _ = parseImportItems(fakeJWT + ",rt-2")
	if len(items) != 1 || !strings.Contains(string(items[0].body), `"refresh_token":"rt-2"`) {
		t.Fatalf("两列 csv: %+v", items)
	}
}

func TestParseImportItemsSkipsHeader(t *testing.T) {
	items, _ := parseImportItems("uid,access_token,refresh_token\n8357470," + fakeJWT)
	if len(items) != 2 {
		t.Fatalf("应保留两行（含 skip）: %+v", items)
	}
	if items[0].Kind != "skip" {
		t.Fatalf("表头没被跳过: %+v", items[0])
	}
	if items[1].Kind != "csv" {
		t.Fatalf("数据行解析错: %+v", items[1])
	}
}

func TestParseImportItemsCallback(t *testing.T) {
	link := "office-raccoon://auth/callback?code=abc123&state=xyz"
	items, _ := parseImportItems(link)
	if len(items) != 1 || items[0].Kind != "callback" || items[0].code != "abc123" {
		t.Fatalf("callback: %+v", items)
	}
}

func TestParseImportItemsMixedAndBadLine(t *testing.T) {
	text := strings.Join([]string{
		"# 注释行忽略",
		"",
		"8357470," + fakeJWT,
		`{"access_token":"` + fakeJWT + `"}`,
		"not a token at all",
		`{"access_token": 不完整的 JSON`,
	}, "\n")
	items, err := parseImportItems(text)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(items) != 4 {
		t.Fatalf("行数=%d want 4: %+v", len(items), items)
	}
	// 坏行必须变成 invalid 而不是让整段失败：一行坏不该拖垮其余行。
	if items[2].Kind != "invalid" || items[3].Kind != "invalid" {
		t.Fatalf("坏行没标 invalid: %+v", items)
	}
	if items[0].Line != 3 || items[1].Line != 4 {
		t.Fatalf("行号没对上原文: %+v", items)
	}
}

func TestPreviewHidesFullToken(t *testing.T) {
	item := parseImportLine(fakeJWT)
	if len(item.Preview) > 30 {
		t.Fatalf("预览太长，可能泄露 token: %q", item.Preview)
	}
	if item.Preview == fakeJWT {
		t.Fatal("预览不该等于完整 token")
	}
}

func TestDedupeUIDs(t *testing.T) {
	got := dedupeUIDs([]string{"a", " a ", "", "b", "a"})
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("dedupe: %v", got)
	}
}
