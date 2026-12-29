package content

import (
	"context"
	"errors"

	"github.com/piperhex/remoteai-admin/internal/updatesharing"
)

func (s *service) readUpdates(ctx context.Context, topic string) (any, error) {
	deps := *s.deps
	deps.DB = deps.DB.WithContext(ctx)
	reader := &service{deps: &deps, currency: s.currency}
	switch topic {
	case "announcement":
		item, err := reader.currentAnnouncement()
		return presentAnnouncement(item, true), err
	case "notifications":
		return reader.notifications(true)
	case "faqs":
		return reader.faqs(true)
	case "currency-rates":
		return reader.currencyRates(ctx, true)
	case "token-cost-presets":
		return reader.tokenPricing()
	case "title-settings":
		policy, err := ReadChatPolicy(deps.DB)
		return policy["titleSettings"], err
	case "update-sharing":
		return updatesharing.Read(deps.DB)
	}
	return nil, errors.New("unknown public topic")
}
