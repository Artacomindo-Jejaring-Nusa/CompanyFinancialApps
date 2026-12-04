package v1

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"finance-webapps/backend/internal/domain"
	"finance-webapps/backend/pkg/utils"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type IntegrationHandler struct {
	db                  *gorm.DB
	paymentScheduleRepo domain.PaymentScheduleRepository
}

func NewIntegrationHandler(db *gorm.DB, paymentScheduleRepo domain.PaymentScheduleRepository) *IntegrationHandler {
	return &IntegrationHandler{
		db:                  db,
		paymentScheduleRepo: paymentScheduleRepo,
	}
}

// resolvePeriodParam extracts period (YYYY-MM) from `period` or `year`+`month` query params.
func resolvePeriodParam(c *gin.Context) string {
	if p := strings.TrimSpace(c.Query("period")); p != "" {
		return p
	}
	yStr := strings.TrimSpace(c.Query("year"))
	mStr := strings.TrimSpace(c.Query("month"))
	if yStr == "" || mStr == "" {
		return ""
	}
	y, errY := strconv.Atoi(yStr)
	m, errM := strconv.Atoi(mStr)
	if errY != nil || errM != nil || y <= 0 || m < 1 || m > 12 {
		return ""
	}
	return fmt.Sprintf("%04d-%02d", y, m)
}

func applySchedulePeriodDateFilter(q *gorm.DB, period, startDate, endDate string) *gorm.DB {
	if period != "" {
		q = q.Where("payment_schedules.period = ?", period)
	}
	if startDate != "" {
		q = q.Where("payment_schedules.due_date >= ?", startDate)
	}
	if endDate != "" {
		q = q.Where("payment_schedules.due_date <= ?", endDate)
	}
	return q
}

// Health check and token verification for SaaS HRMS
func (h *IntegrationHandler) GetHealth(c *gin.Context) {
	apiKeyName, _ := c.Get("apiKeyName")
	scopes, _ := c.Get("scopes")

	utils.SuccessResponse(c, http.StatusOK, "Integration API connection verified successfully", gin.H{
		"status":      "OPERATIONAL",
		"version":     "v1",
		"service":     "FSPMS Payment & Financial Integration API",
		"server_time": time.Now().Format(time.RFC3339),
		"client": gin.H{
			"app_name": apiKeyName,
			"scopes":   scopes,
		},
	}, nil)
}

// Aggregated Payment Reports specifically designed for SaaS HRMS synchronization
func (h *IntegrationHandler) GetPaymentReports(c *gin.Context) {
	ctx := c.Request.Context()

	period := resolvePeriodParam(c)
	startDate := strings.TrimSpace(c.Query("start_date"))
	endDate := strings.TrimSpace(c.Query("end_date"))

	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())

	type SummaryStat struct {
		TotalSchedules         int64   `json:"total_schedules"`
		TotalCustomers         int64   `json:"total_customers"`
		ActiveServicesCount    int64   `json:"active_services_count"`
		TotalBillingAmount     float64 `json:"total_billing_amount"`
		TotalAmount            float64 `json:"total_amount"`
		TotalPaidAmount        float64 `json:"total_paid_amount"`
		PaidAmount             float64 `json:"paid_amount"`
		TotalOutstandingAmount float64 `json:"total_outstanding_amount"`
		RemainingDue           float64 `json:"remaining_due"`
		TotalOverdueAmount     float64 `json:"total_overdue_amount"`
		PaidCount              int64   `json:"paid_count"`
		UpcomingCount          int64   `json:"upcoming_count"`
		OverdueCount           int64   `json:"overdue_count"`
		Currency               string  `json:"currency"`
		Period                 string  `json:"period"`
	}

	var stat SummaryStat
	summaryQuery := h.db.WithContext(ctx).Table("payment_schedules").
		Joins("LEFT JOIN services ON services.id = payment_schedules.service_id").
		Where("payment_schedules.status != 'CANCELLED'")
	summaryQuery = applySchedulePeriodDateFilter(summaryQuery, period, startDate, endDate)

	summaryQuery.Select(`
		COUNT(payment_schedules.id) as total_schedules,
		COUNT(DISTINCT services.customer_id) as total_customers,
		COUNT(DISTINCT CASE WHEN services.status = 'ACTIVE' THEN services.id END) as active_services_count,
		COALESCE(SUM(payment_schedules.amount), 0) as total_billing_amount,
		COALESCE(SUM(payment_schedules.amount), 0) as total_amount,
		COALESCE(SUM(CASE WHEN payment_schedules.status = 'PAID' THEN payment_schedules.amount ELSE payment_schedules.amount - payment_schedules.remaining_amount END), 0) as total_paid_amount,
		COALESCE(SUM(CASE WHEN payment_schedules.status = 'PAID' THEN payment_schedules.amount ELSE payment_schedules.amount - payment_schedules.remaining_amount END), 0) as paid_amount,
		COALESCE(SUM(CASE WHEN payment_schedules.status != 'PAID' THEN payment_schedules.remaining_amount ELSE 0 END), 0) as total_outstanding_amount,
		COALESCE(SUM(CASE WHEN payment_schedules.status != 'PAID' THEN payment_schedules.remaining_amount ELSE 0 END), 0) as remaining_due,
		COALESCE(SUM(CASE WHEN payment_schedules.status != 'PAID' AND (payment_schedules.status = 'OVERDUE' OR payment_schedules.due_date < ?) THEN payment_schedules.remaining_amount ELSE 0 END), 0) as total_overdue_amount,
		COUNT(CASE WHEN payment_schedules.status = 'PAID' THEN 1 END) as paid_count,
		COUNT(CASE WHEN payment_schedules.status IN ('UPCOMING', 'DUE_SOON', 'DUE_TODAY') THEN 1 END) as upcoming_count,
		COUNT(CASE WHEN payment_schedules.status != 'PAID' AND (payment_schedules.status = 'OVERDUE' OR payment_schedules.due_date < ?) THEN 1 END) as overdue_count
	`, today, today).Scan(&stat)
	stat.Currency = "IDR"
	stat.Period = period

	// Overdue Aging Matrix (matches FSPMS Financial Reports & Forecast buckets across all unpaid overdue schedules)
	type AgingRow struct {
		DueDate         time.Time
		RemainingAmount float64
	}
	var unpaidRows []AgingRow
	agingQuery := h.db.WithContext(ctx).Table("payment_schedules").
		Select("due_date, remaining_amount").
		Where("payment_schedules.status NOT IN ('PAID', 'CANCELLED') AND payment_schedules.remaining_amount > 0 AND payment_schedules.due_date <= ?", today)
	if startDate != "" {
		agingQuery = agingQuery.Where("payment_schedules.due_date >= ?", startDate)
	}
	if endDate != "" {
		agingQuery = agingQuery.Where("payment_schedules.due_date <= ?", endDate)
	}
	agingQuery.Scan(&unpaidRows)

	type AgingBucketDTO struct {
		AgingBucket       string  `json:"aging_bucket"`
		Label             string  `json:"label"`
		InvoiceCount      int64   `json:"invoice_count"`
		TotalAmount       float64 `json:"total_amount"`
		PercentageOfTotal float64 `json:"percentage_of_total"`
	}

	agingBuckets := []AgingBucketDTO{
		{AgingBucket: "0_7_days", Label: "0 - 7 Hari"},
		{AgingBucket: "8_30_days", Label: "8 - 30 Hari"},
		{AgingBucket: "31_60_days", Label: "31 - 60 Hari"},
		{AgingBucket: "over_60_days", Label: "> 60 Hari"},
	}

	var totalAgingAmount float64
	for _, row := range unpaidRows {
		due := time.Date(row.DueDate.Year(), row.DueDate.Month(), row.DueDate.Day(), 0, 0, 0, 0, today.Location())
		daysOverdue := int(today.Sub(due).Hours() / 24)
		if daysOverdue < 0 {
			continue
		}
		idx := 0
		switch {
		case daysOverdue <= 7:
			idx = 0
		case daysOverdue <= 30:
			idx = 1
		case daysOverdue <= 60:
			idx = 2
		default:
			idx = 3
		}
		agingBuckets[idx].InvoiceCount++
		agingBuckets[idx].TotalAmount += row.RemainingAmount
		totalAgingAmount += row.RemainingAmount
	}

	if totalAgingAmount > 0 {
		for i := range agingBuckets {
			agingBuckets[i].PercentageOfTotal = math.Round((agingBuckets[i].TotalAmount/totalAgingAmount)*10000) / 100
		}
	}

	// Provider / Vendor breakdown
	type VendorStat struct {
		ProviderIDFspms   int64   `json:"provider_id_fspms"`
		ProviderID        int64   `json:"provider_id"`
		ProviderName      string  `json:"provider_name"`
		ServiceCategory   string  `json:"service_category"`
		ActiveServices    int64   `json:"active_services"`
		TotalBills        int64   `json:"total_bills"`
		TotalBilling      float64 `json:"total_billing"`
		TotalBilledAmount float64 `json:"total_billed_amount"`
		TotalAmount       float64 `json:"total_amount"`
		TotalPaidAmount   float64 `json:"total_paid_amount"`
		PaidAmount        float64 `json:"paid_amount"`
		PendingDue        float64 `json:"pending_due"`
	}

	vendorStats := make([]VendorStat, 0)
	vQuery := h.db.WithContext(ctx).Table("payment_schedules").
		Joins("JOIN services ON services.id = payment_schedules.service_id").
		Joins("JOIN providers ON providers.id = services.provider_id").
		Joins("LEFT JOIN service_types ON service_types.id = services.service_type_id").
		Where("payment_schedules.status != 'CANCELLED'")
	vQuery = applySchedulePeriodDateFilter(vQuery, period, startDate, endDate)

	vQuery.Select(`
		providers.id as provider_id_fspms,
		providers.id as provider_id,
		providers.provider_name as provider_name,
		COALESCE(NULLIF(MAX(service_types.name), ''), 'Bandwidth & Uplink') as service_category,
		COUNT(DISTINCT CASE WHEN services.status = 'ACTIVE' THEN services.id END) as active_services,
		COUNT(payment_schedules.id) as total_bills,
		COALESCE(SUM(payment_schedules.amount), 0) as total_billing,
		COALESCE(SUM(payment_schedules.amount), 0) as total_billed_amount,
		COALESCE(SUM(payment_schedules.amount), 0) as total_amount,
		COALESCE(SUM(CASE WHEN payment_schedules.status = 'PAID' THEN payment_schedules.amount ELSE payment_schedules.amount - payment_schedules.remaining_amount END), 0) as total_paid_amount,
		COALESCE(SUM(CASE WHEN payment_schedules.status = 'PAID' THEN payment_schedules.amount ELSE payment_schedules.amount - payment_schedules.remaining_amount END), 0) as paid_amount,
		COALESCE(SUM(CASE WHEN payment_schedules.status != 'PAID' THEN payment_schedules.remaining_amount ELSE 0 END), 0) as pending_due
	`).Group("providers.id, providers.provider_name").Order("total_billed_amount DESC").Scan(&vendorStats)

	utils.SuccessResponse(c, http.StatusOK, "Payment reports retrieved successfully for SaaS HRMS", gin.H{
		"period_filter":    period,
		"summary":          stat,
		"overdue_aging":    agingBuckets,
		"providers":        vendorStats,
		"vendor_breakdown": vendorStats,
		"synced_at":        time.Now().Format(time.RFC3339),
	}, nil)
}

// Detailed payment schedules for SaaS HRMS
func (h *IntegrationHandler) GetPaymentsList(c *gin.Context) {
	ctx := c.Request.Context()

	status := strings.TrimSpace(c.Query("status"))
	period := resolvePeriodParam(c)
	search := strings.TrimSpace(c.Query("search"))
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	limitStr := c.Query("limit")
	if limitStr == "" {
		limitStr = c.DefaultQuery("per_page", "50")
	}
	limit, _ := strconv.Atoi(limitStr)
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 500 {
		limit = 50
	}

	filter := domain.PaymentScheduleFilter{
		Status: status,
		Period: period,
		Search: search,
		Page:   page,
		Limit:  limit,
	}

	schedules, total, err := h.paymentScheduleRepo.GetAll(ctx, filter)
	if err != nil {
		utils.InternalServerErrorResponse(c, "Failed to retrieve payments", err.Error())
		return
	}

	// Fetch payment history realizations & voucher references in batch
	type historyAgg struct {
		ScheduleID        uuid.UUID
		TotalRealization  float64
		LatestReference   string
		LatestPaymentDate *time.Time
	}
	historyMap := make(map[uuid.UUID]historyAgg)
	if len(schedules) > 0 {
		scheduleIDs := make([]uuid.UUID, 0, len(schedules))
		for _, s := range schedules {
			scheduleIDs = append(scheduleIDs, s.ID)
		}
		var histories []domain.PaymentHistory
		h.db.WithContext(ctx).
			Where("schedule_id IN ?", scheduleIDs).
			Order("created_at DESC").
			Find(&histories)
		for _, ph := range histories {
			agg := historyMap[ph.ScheduleID]
			agg.ScheduleID = ph.ScheduleID
			agg.TotalRealization += ph.PaymentAmount
			if agg.LatestReference == "" && ph.PaymentReference != "" {
				agg.LatestReference = ph.PaymentReference
			}
			if agg.LatestPaymentDate == nil && !ph.PaymentDate.IsZero() {
				d := ph.PaymentDate
				agg.LatestPaymentDate = &d
			}
			historyMap[ph.ScheduleID] = agg
		}
	}

	type PaymentDTO struct {
		ID               string  `json:"id"`
		ScheduleID       string  `json:"schedule_id"`
		Period           string  `json:"period"`
		ServiceName      string  `json:"service_name"`
		BillName         string  `json:"bill_name"`
		CID              string  `json:"cid"`
		CircuitID        string  `json:"circuit_id"`
		ContractNumber   string  `json:"contract_number"`
		ProviderID       int64   `json:"provider_id"`
		ProviderName     string  `json:"provider_name"`
		ServiceCategory  string  `json:"service_category"`
		CustomerID       int64   `json:"customer_id"`
		CustomerName     string  `json:"customer_name"`
		DueDate          string  `json:"due_date"`
		Amount           float64 `json:"amount"`
		RemainingAmount  float64 `json:"remaining_amount"`
		PaidAmount       float64 `json:"paid_amount"`
		TotalRealization float64 `json:"total_realization"`
		Status           string  `json:"status"`
		PaymentDate      *string `json:"payment_date,omitempty"`
		PaidAt           *string `json:"paid_at,omitempty"`
		VoucherNo        string  `json:"voucher_no"`
		Notes            string  `json:"notes"`
	}

	dtoList := make([]PaymentDTO, 0, len(schedules))
	for _, s := range schedules {
		agg := historyMap[s.ID]

		var pDate *string
		if s.PaymentDate != nil {
			str := s.PaymentDate.Format("2006-01-02")
			pDate = &str
		} else if agg.LatestPaymentDate != nil {
			str := agg.LatestPaymentDate.Format("2006-01-02")
			pDate = &str
		} else if strings.EqualFold(s.Status, "PAID") {
			str := s.DueDate.Format("2006-01-02")
			pDate = &str
		}

		paidAmt := s.Amount - s.RemainingAmount
		if strings.EqualFold(s.Status, "PAID") && paidAmt <= 0 {
			paidAmt = s.Amount
		}
		if paidAmt < 0 {
			paidAmt = 0
		}

		totalRealization := agg.TotalRealization
		if totalRealization <= 0 {
			totalRealization = paidAmt
		}

		idStr := s.ID.String()
		dtoList = append(dtoList, PaymentDTO{
			ID:               idStr,
			ScheduleID:       idStr,
			Period:           s.Period,
			ServiceName:      s.Service.ServiceName,
			BillName:         s.Service.ServiceName,
			CID:              s.Service.CID,
			CircuitID:        s.Service.CID,
			ContractNumber:   s.Service.ContractNumber,
			ProviderID:       s.Service.ProviderID,
			ProviderName:     s.Service.Provider.ProviderName,
			ServiceCategory:  s.Service.ServiceType.Name,
			CustomerID:       s.Service.CustomerID,
			CustomerName:     s.Service.Customer.CustomerName,
			DueDate:          s.DueDate.Format("2006-01-02"),
			Amount:           s.Amount,
			RemainingAmount:  s.RemainingAmount,
			PaidAmount:       paidAmt,
			TotalRealization: totalRealization,
			Status:           strings.ToLower(s.Status),
			PaymentDate:      pDate,
			PaidAt:           pDate,
			VoucherNo:        agg.LatestReference,
			Notes:            s.Notes,
		})
	}

	totalPages := (total + int64(limit) - 1) / int64(limit)
	utils.SuccessResponse(c, http.StatusOK, "Payments list retrieved successfully", dtoList, gin.H{
		"page":        page,
		"limit":       limit,
		"per_page":    limit,
		"total_items": total,
		"total_pages": totalPages,
		"last_page":   totalPages,
	})
}
