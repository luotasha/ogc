package server

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xynogen/ogc/internal/config"
)

type dailyUsage struct {
	Tokens         int64 `json:"tokens"`
	CostMicroCents int64 `json:"cost_micro_cents"`
}

type accountUsage struct {
	Name  string                `json:"name"`
	Days  map[string]dailyUsage `json:"days"`
	Error string                `json:"error,omitempty"`
}

func (s *sessionRouter) adminDailyUsage(w http.ResponseWriter, r *http.Request) {
	rangeValue := r.URL.Query().Get("range")
	if rangeValue == "" {
		rangeValue = "30d"
	}
	if rangeValue != "7d" && rangeValue != "30d" && rangeValue != "90d" {
		http.Error(w, "invalid range", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	accounts := append([]config.Account(nil), s.accounts...)
	s.mu.Unlock()
	results := make([]accountUsage, len(accounts))
	client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var wg sync.WaitGroup
	for i, a := range accounts {
		wg.Add(1)
		go func(i int, a config.Account) {
			defer wg.Done()
			key := a.UsageAPIKey
			if key == "" {
				key = a.APIKey
			}
			results[i].Name = accountName(a, i)
			days, err := fetchDailyUsage(r.Context(), client, "https://opencode.ai/console/api/v2/usage/export?range="+rangeValue, key)
			if err != nil {
				results[i].Error = err.Error()
				return
			}
			results[i].Days = days
		}(i, a)
	}
	wg.Wait()
	_ = json.NewEncoder(w).Encode(results)
}

func fetchDailyUsage(ctx context.Context, client *http.Client, endpoint, key string) (map[string]dailyUsage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("请求创建失败")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法连接 OpenCode")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OpenCode HTTP %d（403 需 Usage Read 权限）", resp.StatusCode)
	}
	return parseDailyUsage(io.LimitReader(resp.Body, 16<<20))
}

func parseDailyUsage(r io.Reader) (map[string]dailyUsage, error) {
	c := csv.NewReader(r)
	head, err := c.Read()
	if err != nil {
		return nil, fmt.Errorf("用量 CSV 无效")
	}
	cols := map[string]int{}
	for i, h := range head {
		cols[strings.TrimPrefix(h, "\ufeff")] = i
	}
	fields := []string{"day", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_5m_tokens", "cache_write_1h_tokens", "cost_micro_cents"}
	for _, f := range fields {
		if _, ok := cols[f]; !ok {
			return nil, fmt.Errorf("用量 CSV 缺少字段 %s", f)
		}
	}
	days := map[string]dailyUsage{}
	for {
		row, e := c.Read()
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, fmt.Errorf("用量 CSV 无效")
		}
		day := row[cols["day"]]
		if _, e := time.Parse("2006-01-02", day); e != nil {
			return nil, fmt.Errorf("用量日期无效")
		}
		d := days[day]
		for _, f := range fields[1:] {
			n, e := strconv.ParseInt(row[cols[f]], 10, 64)
			if e != nil || n < 0 {
				return nil, fmt.Errorf("用量数字无效")
			}
			if f == "cost_micro_cents" {
				d.CostMicroCents += n
			} else {
				d.Tokens += n
			}
		}
		days[day] = d
	}
	return days, nil
}
