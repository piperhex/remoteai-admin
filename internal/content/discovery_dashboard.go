package content

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
)

// Compute distinct visitors independently for every scope. Summing platform or daily counts
// would count an account again whenever it changed platform or returned on another day.
const discoveryReportSQL = `
	SELECT card, platform, '' AS date, COALESCE(SUM(clicks), 0)::bigint AS clicks, COUNT(DISTINCT visitor) AS users
	FROM discovery_card_clicks WHERE day <= ?::date
	GROUP BY CUBE(card, platform)
	UNION ALL
	SELECT card, platform, to_char(day, 'YYYY-MM-DD'), SUM(clicks)::bigint, COUNT(DISTINCT visitor)
	FROM discovery_card_clicks WHERE day BETWEEN ?::date AND ?::date
	GROUP BY day, CUBE(card, platform)
	ORDER BY 1, 3, 2`

type discoveryReportRow struct {
	Card, Platform, Date string
	Clicks, Users        int64
}

type discoveryPlatform struct {
	Platform string `json:"platform"`
	Clicks   int64  `json:"clicks"`
	Users    int64  `json:"users"`
}

type discoveryCounts struct {
	Date      string              `json:"date,omitempty"`
	Clicks    int64               `json:"clicks"`
	Users     int64               `json:"users"`
	Platforms []discoveryPlatform `json:"platforms"`
}

type discoverySeries struct {
	Card  string            `json:"card,omitempty"`
	Total discoveryCounts   `json:"total"`
	Daily []discoveryCounts `json:"daily"`
}

type discoveryReport struct {
	Summary discoverySeries   `json:"summary"`
	Cards   []discoverySeries `json:"cards"`
}

func (s *service) discoveryDashboard(c *gin.Context) {
	days, err := strconv.Atoi(c.DefaultQuery("days", "30"))
	if err != nil || (days != 7 && days != 30 && days != 90) {
		platform.Fail(c, http.StatusBadRequest, "Bad Request")
		return
	}
	report, err := readDiscoveryReport(s.deps.DB.WithContext(c.Request.Context()), days, time.Now())
	platform.Respond(c, report, err)
}

func readDiscoveryReport(db *gorm.DB, days int, now time.Time) (discoveryReport, error) {
	today := statisticsDayStart(now)
	dates := make([]string, days)
	for i := range dates {
		dates[i] = today.AddDate(0, 0, i+1-days).Format(time.DateOnly)
	}
	end := dates[days-1]
	var rows []discoveryReportRow
	if err := db.Raw(discoveryReportSQL, end, dates[0], end).Scan(&rows).Error; err != nil {
		return discoveryReport{}, err
	}
	return buildDiscoveryReport(rows, dates), nil
}

func buildDiscoveryReport(rows []discoveryReportRow, dates []string) discoveryReport {
	type key struct{ card, date string }
	counts := make(map[key]discoveryCounts)
	for _, row := range rows {
		scope := key{row.Card, row.Date}
		group := counts[scope]
		if row.Platform == "" {
			group.Clicks, group.Users = row.Clicks, row.Users
		} else {
			group.Platforms = append(group.Platforms, discoveryPlatform{row.Platform, row.Clicks, row.Users})
		}
		counts[scope] = group
	}
	lookup := func(card, date string) discoveryCounts {
		value := counts[key{card, date}]
		value.Date = date
		if value.Platforms == nil {
			value.Platforms = []discoveryPlatform{}
		}
		return value
	}
	series := func(card string) discoverySeries {
		s := discoverySeries{Card: card, Total: lookup(card, ""), Daily: make([]discoveryCounts, len(dates))}
		for i, date := range dates {
			s.Daily[i] = lookup(card, date)
		}
		return s
	}
	report := discoveryReport{Summary: series(""), Cards: make([]discoverySeries, len(discoveryCards))}
	for i, card := range discoveryCards {
		report.Cards[i] = series(card)
	}
	return report
}
