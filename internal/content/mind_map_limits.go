package content

import (
	"context"
	"errors"
	"math"

	"github.com/piperhex/remoteai-admin/internal/platform"
	"gorm.io/gorm"
)

// MindMapLimits is the account-facing subset of the administrator's chat settings.
type MindMapLimits struct {
	RequestMaxKiB    int64 `json:"mindMapRequestMaxKiB"`
	NodeLimit        int   `json:"mindMapNodeLimit"`
	AttachmentLimit  int   `json:"mindMapAttachmentLimit"`
	AttachmentMaxMiB int64 `json:"mindMapAttachmentMaxMiB"`
}

var mindMapFields = map[string]struct{ fallback, maximum float64 }{
	"mindMapRequestMaxKiB":    {512, 4096},
	"mindMapNodeLimit":        {4000, 20000},
	"mindMapAttachmentLimit":  {256, 1024},
	"mindMapAttachmentMaxMiB": {16, 64},
}

func mapSettings(input map[string]interface{}) (map[string]interface{}, error) {
	values := make(map[string]interface{}, len(mindMapFields))
	for name, field := range mindMapFields {
		value, present := input[name]
		if !present {
			values[name] = field.fallback
			continue
		}
		number, ok := value.(float64)
		if !ok || math.Trunc(number) != number || number < 1 || number > field.maximum {
			return nil, errors.New("invalid mind map limit")
		}
		values[name] = number
	}
	return values, nil
}

// An older admin page does not send the new fields when editing unrelated settings.
func preserveMapLimits(tx *gorm.DB, input, policy map[string]interface{}) error {
	var previous map[string]interface{}
	for name := range mindMapFields {
		if _, present := input[name]; present {
			continue
		}
		if previous == nil {
			var err error
			if previous, err = ReadChatPolicy(tx); err != nil {
				return err
			}
		}
		policy[name] = previous[name]
	}
	return nil
}

// ReadMindMapLimits uses the same invalidated policy cache for reads and upload validation.
func ReadMindMapLimits(ctx context.Context, deps *platform.Dependencies) (MindMapLimits, error) {
	policy, err := CachedChatPolicyContext(ctx, deps)
	if err != nil {
		return MindMapLimits{}, err
	}
	values, err := mapSettings(policy)
	if err != nil {
		return MindMapLimits{}, err
	}
	return MindMapLimits{
		RequestMaxKiB:    int64(values["mindMapRequestMaxKiB"].(float64)),
		NodeLimit:        int(values["mindMapNodeLimit"].(float64)),
		AttachmentLimit:  int(values["mindMapAttachmentLimit"].(float64)),
		AttachmentMaxMiB: int64(values["mindMapAttachmentMaxMiB"].(float64)),
	}, nil
}
