package httpapi

import (
	"html/template"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/text/currency"

	"mcp-hosting/internal/platform/commerce"
	"mcp-hosting/internal/platform/identity"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/security"
)

type portalOrderRow struct {
	SiteID    string
	SiteName  string
	OrderID   string
	Number    string
	Status    string
	Total     string
	CreatedAt string
	ItemCount int
	URL       string
}

type portalOrderItemRow struct {
	Title     string
	Quantity  string
	UnitPrice string
	Total     string
}

type portalOrderDetail struct {
	SiteID        string
	SiteName      string
	OrderID       string
	Number        string
	Status        string
	Total         string
	CreatedAt     string
	Version       int64
	Items         []portalOrderItemRow
	StatusOptions []string
	TotalLabel    string
	BackURL       string
}

func minorLabel(amount int64, code string) string {
	unit, err := currency.ParseISO(code)
	if err != nil {
		return strconv.FormatInt(amount, 10) + " мин. ед. " + code
	}
	scale, _ := currency.Standard.Rounding(unit)
	return commerce.FormatQuantity(amount, scale) + " " + code
}

func orderTotalLabel(order commerce.Order) string {
	return minorLabel(order.TotalMinor, order.Currency)
}

func orderItemTitle(snapshot map[string]any) string {
	if title, ok := snapshot["title"].(string); ok && title != "" {
		return title
	}
	return "—"
}

// loadPortalOrders populates the account-scoped order list and optional detail.
// PII is deliberately not rendered in the portal; it remains available only
// through the management API with commerce:pii:read.
func (s *Server) loadPortalOrders(r *http.Request, user identity.User, role security.Role, view *portalView, sites []model.Site) error {
	if s.deps.Commerce == nil || !role.Allows(security.ScopeCommerceOrdersRead) {
		return nil
	}
	view.CanReadOrders = true
	view.CanUpdateOrders = role.Allows(security.ScopeCommerceOrdersWrite)
	ctx := r.Context()
	accountID := view.SelectedAccount.ID
	byID := make(map[string]model.Site, len(sites))
	for _, site := range sites {
		byID[site.ID] = site
		page, err := s.deps.Commerce.ListOrders(ctx, site.ID, commerce.OrderFilter{Limit: 50})
		if err != nil {
			return err
		}
		for _, order := range page.Items {
			view.Orders = append(view.Orders, portalOrderRow{
				SiteID: site.ID, SiteName: site.Name, OrderID: order.ID,
				Number: order.Number, Status: order.Status,
				Total:     minorLabel(order.TotalMinor, order.Currency),
				CreatedAt: order.CreatedAt, ItemCount: order.ItemCount,
				URL: portalURL(accountID, "orders") + "&site_id=" + url.QueryEscape(site.ID) +
					"&order_id=" + url.QueryEscape(order.ID),
			})
		}
	}
	sort.SliceStable(view.Orders, func(i, j int) bool {
		if view.Orders[i].CreatedAt == view.Orders[j].CreatedAt {
			return view.Orders[i].OrderID > view.Orders[j].OrderID
		}
		return view.Orders[i].CreatedAt > view.Orders[j].CreatedAt
	})
	if len(view.Orders) > 100 {
		view.Orders = view.Orders[:100]
	}
	siteID := strings.TrimSpace(r.URL.Query().Get("site_id"))
	orderID := strings.TrimSpace(r.URL.Query().Get("order_id"))
	site, owned := byID[siteID]
	if !owned || orderID == "" {
		return nil
	}
	order, err := s.deps.Commerce.GetOrder(ctx, site.ID, orderID, false)
	if err != nil {
		return nil
	}
	detail := &portalOrderDetail{
		SiteID: site.ID, SiteName: site.Name, OrderID: order.ID, Number: order.Number,
		Status: order.Status, Total: orderTotalLabel(order), CreatedAt: order.CreatedAt,
		Version: order.Version, TotalLabel: orderTotalLabel(order),
		BackURL: portalURL(accountID, "orders"),
	}
	for _, item := range order.Items {
		detail.Items = append(detail.Items, portalOrderItemRow{
			Title: orderItemTitle(item.ProductSnapshot), Quantity: item.Quantity,
			UnitPrice: minorLabel(item.PriceMinor, order.Currency),
			Total:     minorLabel(item.TotalMinor, order.Currency),
		})
	}
	for _, candidate := range []string{commerce.StatusProcessing, commerce.StatusCompleted, commerce.StatusCancelled} {
		if candidate != order.Status && commerce.ValidTransition(order.Status, candidate) {
			detail.StatusOptions = append(detail.StatusOptions, candidate)
		}
	}
	view.OrderDetail = detail
	return nil
}

func (s *Server) handlePortalOrderStatus(w http.ResponseWriter, r *http.Request) {
	if s.deps.Commerce == nil {
		s.writeError(w, r, errNotFound("resource not found"))
		return
	}
	_, user, ok := s.requirePortal(w, r)
	if !ok {
		return
	}
	accountID := strings.TrimSpace(r.PostFormValue("account_id"))
	role, ok := s.portalRequireRole(w, r, user, accountID, security.RoleMember)
	if !ok {
		return
	}
	principal := security.Principal{
		ID: "usr:" + user.ID, UserID: user.ID, AccountID: accountID, Role: role,
		Kind: "user", Audience: "portal",
		Scopes: security.NewScopeSet(security.ScopeSitesRead, security.ScopeCommerceOrdersWrite),
	}
	if err := principal.Require(security.ScopeCommerceOrdersWrite); err != nil {
		s.renderPage(w, http.StatusForbidden, "Недостаточно прав", user,
			template.HTML(`<p class="error">Недостаточно прав для изменения заказа.</p>`))
		return
	}
	siteID := strings.TrimSpace(r.PostFormValue("site_id"))
	orderID := strings.TrimSpace(r.PostFormValue("order_id"))
	status := commerce.NormalizeStatus(r.PostFormValue("status"))
	expectedVersion, _ := strconv.ParseInt(r.PostFormValue("expected_version"), 10, 64)
	if _, err := s.deps.Sites.GetOwned(r.Context(), principal, siteID, ""); err != nil {
		s.writeError(w, r, err)
		return
	}
	if !commerce.ValidStatus(status) {
		s.writeError(w, r, errValidation("status", "unknown order status"))
		return
	}
	_, _, err := s.deps.Commerce.UpdateOrderStatus(r.Context(), siteID, orderID, status, expectedVersion)
	if err != nil {
		message := "Не удалось изменить статус заказа"
		if err == commerce.ErrInvalidTransition || err == commerce.ErrStaleVersion {
			message = "Заказ уже изменился или переход статуса недопустим; обновите страницу"
		}
		target := portalURL(accountID, "orders") + "&site_id=" + url.QueryEscape(siteID) +
			"&order_id=" + url.QueryEscape(orderID) + "&message=" + url.QueryEscape(message)
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}
	s.deps.Commerce.RecordAudit(r.Context(), "commerce.order.status", siteID, principal.ID,
		requestIDFrom(r.Context()), orderID+" "+status)
	target := portalURL(accountID, "orders") + "&site_id=" + url.QueryEscape(siteID) +
		"&order_id=" + url.QueryEscape(orderID) + "&message=" + url.QueryEscape("Статус заказа обновлён")
	http.Redirect(w, r, target, http.StatusSeeOther)
}
