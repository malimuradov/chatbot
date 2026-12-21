package bazon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	// AdResolverModeNone is the default: the autoload/listing ID from the chat
	// description is never guessed to be a product ID.
	AdResolverModeNone = "none"
	// AdResolverModeDocumented may only be used when the Bazon documentation
	// describes a supported lookup method. The current Swagger dump does not,
	// so NewAdResolver rejects this mode instead of inventing getAd/internal
	// requests.
	AdResolverModeDocumented = "documented"

	// AdminReasonAutoloadUndetermined is shown to the administrator when a
	// chat carries an autoload ID but no product can be resolved from it.
	AdminReasonAutoloadUndetermined = "товар по ID автозагрузки не определён"
)

// ErrAdResolverNotDocumented is returned when a documented autoload-ID lookup
// is requested although the available Bazon documentation proves none.
var ErrAdResolverNotDocumented = errors.New("в документации Bazon External API 2.0 не описан метод поиска товара по ID из Автозагрузки")

// AdResolver maps the autoload/listing ID from chat.description to a Bazon
// product ID. Implementations must only use documented API methods.
type AdResolver interface {
	ResolveProductID(ctx context.Context, autoloadID string) (productID int, found bool, err error)
}

type noneAdResolver struct{}

func (noneAdResolver) ResolveProductID(context.Context, string) (int, bool, error) {
	return 0, false, nil
}

// NewAdResolver returns the resolver for mode. Empty and "none" are the safe
// default (not determined). "documented" is rejected because the available
// documentation has no supported lookup; no undocumented endpoint is called.
func NewAdResolver(mode string) (AdResolver, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", AdResolverModeNone:
		return noneAdResolver{}, nil
	case AdResolverModeDocumented:
		return nil, ErrAdResolverNotDocumented
	default:
		return nil, fmt.Errorf("неизвестный режим AdResolver %q (допустимо: %s)", mode, AdResolverModeNone)
	}
}

// SetAdResolver installs a resolver for autoload IDs. nil restores the safe
// "none" default.
func (s *Service) SetAdResolver(r AdResolver) {
	if s == nil {
		return
	}
	if r == nil {
		r = noneAdResolver{}
	}
	s.mu.Lock()
	s.adResolver = r
	s.mu.Unlock()
}

func (s *Service) adResolverSnapshot() AdResolver {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.adResolver == nil {
		return noneAdResolver{}
	}
	return s.adResolver
}

// handleAutoload resolves the chat listing's autoload ID to a Bazon product
// card. When the product is not determined, it returns a no-draft admin
// handoff; when it is resolved, the documented getProduct(with=chars) chain
// supplies price, stock, by_storages and pictures_urls for the existing photo
// pipeline.
func (s *Service) handleAutoload(ctx context.Context, sess Session, msg Message) (Outcome, bool) {
	autoloadID := strings.TrimSpace(msg.AutoloadID)
	if autoloadID == "" {
		return Outcome{}, false
	}
	productID, found, err := s.adResolverSnapshot().ResolveProductID(ctx, autoloadID)
	if err != nil || !found || productID <= 0 {
		return Outcome{
			Handled:     true,
			Method:      "ad_resolver",
			NeedsAdmin:  true,
			AdminReason: AdminReasonAutoloadUndetermined,
			Err:         err,
		}, true
	}

	raw, err := s.client.Read(ctx, sess, "getProduct", map[string]any{
		"id":   productID,
		"with": []string{"chars"},
	})
	if err != nil {
		return Outcome{
			Handled:     true,
			Method:      "getProduct",
			NeedsAdmin:  true,
			AdminReason: AdminReasonAutoloadUndetermined,
			Err:         err,
		}, true
	}
	var env struct {
		Product productInfo `json:"product"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Product.ID <= 0 {
		if err == nil {
			err = fmt.Errorf("getProduct: empty product card")
		}
		return Outcome{
			Handled:     true,
			Method:      "getProduct",
			NeedsAdmin:  true,
			AdminReason: AdminReasonAutoloadUndetermined,
			Err:         err,
		}, true
	}
	p := env.Product
	collectAll := normalizePhotoRequest(sess.PhotoRequest) == PhotoRequestAll ||
		normalizePhotoRequest(sess.PhotoRequest) == PhotoRequestMore
	photos, unidentified := collectPartPhotosChecked([]partCandidate{{Product: p}}, collectAll)
	if unidentified {
		return Outcome{
			Handled:     true,
			Method:      "getProduct",
			Reply:       "Не удалось определить карточку товара для подбора фото. Уточните, пожалуйста, деталь и автомобиль.",
			NeedsAdmin:  true,
			AdminReason: "Bazon card cannot be identified for photo attachment",
		}, true
	}
	return Outcome{
		Handled: true,
		Method:  "getProduct",
		Reply:   formatAutoloadProductReply(p, len(photos) > 0),
		Photos:  photos,
	}, true
}

func formatAutoloadProductReply(p productInfo, hasPhotos bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Товар: %s.", productDisplayName(p))
	if cond := strings.TrimSpace(string(p.Chars.Condition)); cond != "" {
		fmt.Fprintf(&b, "\nСостояние: %s.", truncateRunes(cond, 80))
	} else if used := strings.TrimSpace(string(p.Used)); used != "" {
		fmt.Fprintf(&b, "\nСостояние: %s.", truncateRunes(used, 80))
	}
	if p.Price != nil {
		fmt.Fprintf(&b, "\nЦена: %s ₽.", formatPrice(*p.Price))
	}
	total, reserved, haveTotal := 0.0, 0.0, false
	if p.Amount != nil {
		total = float64(*p.Amount)
		haveTotal = true
	}
	if p.Reserved != nil {
		reserved = float64(*p.Reserved)
	}
	if haveTotal {
		free := total - reserved
		if free < 0 {
			free = 0
		}
		fmt.Fprintf(&b, "\nВ наличии: %s шт. (свободно %s шт.).", formatQty(total), formatQty(free))
	}
	if len(p.ByStorages) > 0 {
		parts := make([]string, 0, len(p.ByStorages))
		for _, st := range p.ByStorages {
			free := st.Amount - st.Reserved
			if free < 0 {
				free = 0
			}
			parts = append(parts, fmt.Sprintf("склад #%d — свободно %s шт.", st.StorageID, formatQty(free)))
		}
		fmt.Fprintf(&b, "\nОстатки по складам: %s.", strings.Join(parts, ", "))
	}
	if in := strings.TrimSpace(string(p.InStorages)); in != "" {
		fmt.Fprintf(&b, "\nСклады: %s.", in)
	}
	if hasPhotos {
		b.WriteString("\nФото прикрепляю к сообщению.")
	}
	return strings.TrimSpace(b.String())
}

func formatQty(v float64) string {
	if v == float64(int64(v)) {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}
