package migrate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"
)

type apiClient struct {
	base, token string
	hc          *http.Client
}

func newAPIClient(base, user, pass string) (*apiClient, error) {
	c := &apiClient{base: strings.TrimRight(base, "/"), hc: &http.Client{Timeout: 120 * time.Second}}
	body, _ := json.Marshal(map[string]string{"identity": user, "password": pass})
	resp, err := c.hc.Post(c.base+"/api/collections/_superusers/auth-with-password", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("auth %s: %d %s", base, resp.StatusCode, truncate(string(b), 200))
	}
	var r struct{ Token string }
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	c.token = r.Token
	return c, nil
}

func (c *apiClient) get(path string) (int, any, error) {
	req, _ := http.NewRequest("GET", c.base+path, nil)
	req.Header.Set("Authorization", c.token)
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var v any
	_ = json.Unmarshal(b, &v)
	return resp.StatusCode, v, nil
}

// firstDiff returns the path of the first difference between two decoded JSON values ("" when equal).
func firstDiff(path string, a, b any) string {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			return path + " (type)"
		}
		keys := map[string]bool{}
		for k := range x {
			keys[k] = true
		}
		for k := range y {
			keys[k] = true
		}
		for _, k := range sortedKeys(keys) {
			if d := firstDiff(path+"."+k, x[k], y[k]); d != "" {
				return d
			}
		}
		return ""
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return path + " (array length/type)"
		}
		for i := range x {
			if d := firstDiff(fmt.Sprintf("%s[%d]", path, i), x[i], y[i]); d != "" {
				return d
			}
		}
		return ""
	}
	if !reflect.DeepEqual(a, b) {
		return fmt.Sprintf("%s (%v != %v)", path, truncate(fmt.Sprint(a), 60), truncate(fmt.Sprint(b), 60))
	}
	return ""
}

func cmdAPIDiff(o *options, a, b, user, pass string, sample, pages int) error {
	ctx := context.Background()
	if a == "" || b == "" || user == "" || pass == "" {
		return fmt.Errorf("-a, -b, -user and -pass are required")
	}
	ca, err := newAPIClient(a, user, pass)
	if err != nil {
		return err
	}
	cb, err := newAPIClient(b, user, pass)
	if err != nil {
		return err
	}
	src, err := openSQLite(o.sqlitePath, true)
	if err != nil {
		return err
	}
	defer src.Close()
	rows, err := src.QueryContext(ctx, "SELECT name FROM _collections ORDER BY name")
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()

	rng := rand.New(rand.NewSource(20261114))
	var compared, diffs, errs int
	var details []string
	expected := 0
	record := func(coll, what, d string) {
		// expected, documented differences: an empty autodate "created" is filled with the row's "updated"
		// (only when the copy ran with -empty-autodate=updated, so pass the same flag to apidiff), the diff user itself is created separately on each server, and signing in
		// to each server for the diff refreshes that user's auth origin (_authOrigins.updated) at its own moment
		if (emptyAutodate == "updated" && strings.Contains(d, ".created ( != ")) || (coll == "_superusers" && strings.Contains(d, ".created (")) ||
			(coll == "_authOrigins" && strings.Contains(d, ".updated (")) {
			expected++
			return
		}
		diffs++
		details = append(details, fmt.Sprintf("%s %s: %s", coll, what, d))
	}
	check := func(coll, what, path string) {
		sa, va, ea := ca.get(path)
		sb, vb, eb := cb.get(path)
		if ea != nil || eb != nil {
			errs++
			details = append(details, fmt.Sprintf("%s %s: request error %v %v", coll, what, ea, eb))
			return
		}
		compared++
		if sa != sb {
			record(coll, what, fmt.Sprintf("status %d vs %d", sa, sb))
			return
		}
		if d := firstDiff("", va, vb); d != "" {
			record(coll, what, d)
		}
	}
	for _, n := range names {
		var total int64
		if err := src.QueryRowContext(ctx, "SELECT count(*) FROM "+qlite(n)).Scan(&total); err != nil {
			return err
		}
		check(n, "list totals", "/api/collections/"+n+"/records?perPage=1&sort=id")
		if total == 0 {
			continue
		}
		// random records by id
		idr, err := src.QueryContext(ctx, "SELECT id FROM "+qlite(n)+" ORDER BY random() LIMIT ?", sample)
		if err != nil {
			return err
		}
		var ids []string
		for idr.Next() {
			var id string
			_ = idr.Scan(&id)
			ids = append(ids, id)
		}
		idr.Close()
		sort.Strings(ids)
		for _, id := range ids {
			check(n, "record "+id, "/api/collections/"+n+"/records/"+id)
		}
		// random list pages (sorted by id so the order is defined on both engines)
		const per = 50
		maxPage := int((total + per - 1) / per)
		for i := 0; i < pages; i++ {
			p := 1 + rng.Intn(maxPage)
			check(n, fmt.Sprintf("page %d", p), fmt.Sprintf("/api/collections/%s/records?perPage=%d&page=%d&sort=id", n, per, p))
		}
	}
	fmt.Printf("apidiff: %d collections, %d responses compared (record by id, list pages sorted by id, totals), %d unexpected differences, %d expected (empty created filled from updated; the diff user's own created and sign-in times), %d request errors\n", len(names), compared, diffs, expected, errs)
	for _, d := range details {
		fmt.Println("  DIFF", d)
	}
	if o.report != "" {
		_ = writeReport(o.report, []byte(jsonOf(map[string]any{"compared": compared, "differences": details})))
	}
	if diffs > 0 || errs > 0 {
		return fmt.Errorf("apidiff found %d differences and %d errors", diffs, errs)
	}
	fmt.Println("apidiff: PASS")
	return nil
}

func cmdAll(o *options, auxDB, tier string) error {
	fullMax, orphans := 200_000, false
	if tier == "full" {
		fullMax, orphans = int(^uint(0)>>1), true
	}
	base := o.report
	for _, step := range []struct {
		name string
		f    func() error
	}{
		{"schema", func() error { return cmdSchema(o, auxDB, false) }},
		{"copy", func() error { return cmdCopy(o) }},
		{"indexes", func() error { return cmdIndexes(o, auxDB) }},
		{"verify", func() error { return cmdVerify(o, fullMax, 10, orphans) }},
	} {
		t := time.Now()
		if base != "" {
			o.report = strings.TrimSuffix(base, ".json") + "-" + step.name + ".json" // one report per step
		}
		fmt.Printf("== %s\n", step.name)
		if err := step.f(); err != nil {
			return fmt.Errorf("%s: %w", step.name, err)
		}
		fmt.Printf("== %s done in %s\n", step.name, time.Since(t).Round(time.Millisecond))
	}
	return nil
}
