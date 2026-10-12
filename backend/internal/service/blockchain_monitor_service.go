package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/paymentorder"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/payment/provider"
)

// BlockchainMonitorService 区块链监控服务
// 定期轮询区块链，检测 USDT 充值交易并自动完成订单。
// TRC20 使用 Tronscan public API（无需 API key）。
// ERC20 优先 Blockscout 公开接口，其次 Etherscan（需要 API key）。
type BlockchainMonitorService struct {
	entClient      *dbent.Client
	paymentService *PaymentService

	// 监控配置（启动时由 env / DB settings 注入）
	trc20Config *provider.BlockchainMonitorConfig
	erc20Config *provider.BlockchainMonitorConfig

	// 运行状态
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	isRunning bool
	mu        sync.RWMutex
}

// NewBlockchainMonitorService 创建监控服务
func NewBlockchainMonitorService(
	entClient *dbent.Client,
	paymentService *PaymentService,
	trc20Config, erc20Config *provider.BlockchainMonitorConfig,
) *BlockchainMonitorService {
	ctx, cancel := context.WithCancel(context.Background())

	return &BlockchainMonitorService{
		entClient:      entClient,
		paymentService: paymentService,
		trc20Config:    trc20Config,
		erc20Config:    erc20Config,
		ctx:            ctx,
		cancel:         cancel,
	}
}

// Start 启动监控服务
func (s *BlockchainMonitorService) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.isRunning {
		return fmt.Errorf("blockchain monitor already running")
	}

	s.isRunning = true

	if s.trc20Config != nil {
		s.wg.Add(1)
		go s.monitorNetwork(s.trc20Config, "TRC20")
	}

	if s.erc20Config != nil {
		s.wg.Add(1)
		go s.monitorNetwork(s.erc20Config, "ERC20")
	}

	slog.Info("[BlockchainMonitor] service started",
		"trc20", s.trc20Config != nil,
		"erc20", s.erc20Config != nil,
	)
	return nil
}

// Stop 停止监控服务
func (s *BlockchainMonitorService) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.isRunning {
		return nil
	}

	s.cancel()
	s.wg.Wait()
	s.isRunning = false

	slog.Info("[BlockchainMonitor] service stopped")
	return nil
}

// monitorNetwork 监控单个网络的循环
func (s *BlockchainMonitorService) monitorNetwork(config *provider.BlockchainMonitorConfig, networkName string) {
	defer s.wg.Done()

	ticker := time.NewTicker(config.PollInterval)
	defer ticker.Stop()

	slog.Info("[BlockchainMonitor] started monitoring network",
		"network", networkName,
		"interval", config.PollInterval,
		"deposit", config.DepositAddress,
	)

	// 启动后立即跑一轮，不等第一个 tick
	if err := s.checkPendingOrders(config, networkName); err != nil {
		slog.Error("[BlockchainMonitor] failed to check pending orders",
			"network", networkName,
			"error", err,
		)
	}

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if err := s.checkPendingOrders(config, networkName); err != nil {
				slog.Error("[BlockchainMonitor] failed to check pending orders",
					"network", networkName,
					"error", err,
				)
			}
		}
	}
}

// checkPendingOrders 查询并核查该网络下所有待支付 USDT 订单
func (s *BlockchainMonitorService) checkPendingOrders(config *provider.BlockchainMonitorConfig, networkName string) error {
	ctx := context.Background()

	paymentTypes := usdtPaymentTypesForNetwork(networkName)
	orders, err := s.entClient.PaymentOrder.Query().
		Where(
			paymentorder.StatusEQ(OrderStatusPending),
			paymentorder.PaymentTypeIn(paymentTypes...),
			paymentorder.ExpiresAtGT(time.Now()),
		).
		All(ctx)
	if err != nil {
		return fmt.Errorf("query pending orders: %w", err)
	}

	// 兼容旧订单：crypto_network 为空时按 payment_type / 配置地址回填后仍可匹配
	filtered := make([]*dbent.PaymentOrder, 0, len(orders))
	for _, order := range orders {
		if orderMatchesNetwork(order, networkName, config.DepositAddress) {
			filtered = append(filtered, order)
		}
	}

	if len(filtered) == 0 {
		return nil
	}

	slog.Info("[BlockchainMonitor] checking pending orders",
		"network", networkName,
		"count", len(filtered),
	)

	for _, order := range filtered {
		if err := s.checkOrder(ctx, order, config); err != nil {
			slog.Error("[BlockchainMonitor] failed to check order",
				"order_id", order.ID,
				"error", err,
			)
		}
	}

	return nil
}

func usdtPaymentTypesForNetwork(networkName string) []string {
	switch strings.ToUpper(networkName) {
	case "ERC20":
		return []string{string(payment.TypeUSDTERC20), string(payment.TypeUSDT)}
	default:
		return []string{string(payment.TypeUSDTTRC20), string(payment.TypeUSDT)}
	}
}

func orderMatchesNetwork(order *dbent.PaymentOrder, networkName, depositAddress string) bool {
	if order == nil {
		return false
	}
	if order.CryptoNetwork != nil && strings.TrimSpace(*order.CryptoNetwork) != "" {
		return strings.EqualFold(*order.CryptoNetwork, networkName)
	}
	switch order.PaymentType {
	case string(payment.TypeUSDTERC20):
		return strings.EqualFold(networkName, "ERC20")
	case string(payment.TypeUSDTTRC20):
		return strings.EqualFold(networkName, "TRC20")
	case string(payment.TypeUSDT):
		// 旧订单：用收款地址判断
		addr := ""
		if order.CryptoAddress != nil {
			addr = *order.CryptoAddress
		}
		if addr == "" && order.QrCode != nil {
			addr = strings.SplitN(*order.QrCode, "?", 2)[0]
		}
		return strings.EqualFold(strings.TrimSpace(addr), strings.TrimSpace(depositAddress))
	default:
		return false
	}
}

// checkOrder 对单个订单执行链上核查
func (s *BlockchainMonitorService) checkOrder(ctx context.Context, order *dbent.PaymentOrder, config *provider.BlockchainMonitorConfig) error {
	depositAddress := resolveOrderDepositAddress(order, config.DepositAddress)
	if depositAddress == "" || order.PayAmount <= 0 {
		return nil
	}

	// 回填缺失的 crypto 字段，方便后续轮询与前端展示
	if order.CryptoAddress == nil || order.CryptoNetwork == nil {
		upd := s.entClient.PaymentOrder.UpdateOneID(order.ID).
			SetCryptoAddress(depositAddress).
			SetCryptoNetwork(config.NetworkID).
			SetCryptoCurrency("USDT")
		if config.RequiredConfirms > 0 {
			upd.SetCryptoRequiredConfirmations(config.RequiredConfirms)
		}
		if _, err := upd.Save(ctx); err != nil {
			slog.Warn("[BlockchainMonitor] failed to backfill crypto fields", "order_id", order.ID, "error", err)
		} else {
			addr := depositAddress
			net := config.NetworkID
			order.CryptoAddress = &addr
			order.CryptoNetwork = &net
		}
	}

	expectedAmount := order.PayAmount
	tx, err := s.fetchTransaction(config, depositAddress, expectedAmount, order.CreatedAt)
	if err != nil {
		return fmt.Errorf("fetch transaction: %w", err)
	}
	if tx == nil {
		return nil
	}

	// 已占用的 tx hash 不重复认领
	if tx.TxHash != "" {
		used, err := s.entClient.PaymentOrder.Query().
			Where(
				paymentorder.CryptoTxHashEQ(tx.TxHash),
				paymentorder.IDNEQ(order.ID),
			).
			Exist(ctx)
		if err != nil {
			return fmt.Errorf("check tx hash reuse: %w", err)
		}
		if used {
			slog.Info("[BlockchainMonitor] tx already claimed by another order",
				"order_id", order.ID,
				"tx_hash", tx.TxHash,
			)
			return nil
		}
	}

	// 确认数不足：先记下 hash，等下一轮
	if tx.Confirmations < config.RequiredConfirms {
		slog.Debug("[BlockchainMonitor] waiting for confirmations",
			"order_id", order.ID,
			"confirmations", tx.Confirmations,
			"required", config.RequiredConfirms,
			"tx_hash", tx.TxHash,
		)
		if tx.TxHash != "" {
			_, _ = s.entClient.PaymentOrder.UpdateOneID(order.ID).
				SetCryptoTxHash(tx.TxHash).
				SetCryptoConfirmations(tx.Confirmations).
				Save(ctx)
		}
		return nil
	}

	if !strings.EqualFold(tx.ToAddress, depositAddress) {
		return nil
	}

	paidAmount := roundTo6Decimals(tx.Amount)
	expected := roundTo6Decimals(expectedAmount)
	if paidAmount < expected {
		slog.Debug("[BlockchainMonitor] on-chain amount below order amount",
			"order_id", order.ID,
			"paid", paidAmount,
			"expected", expected,
		)
		return nil
	}

	slog.Info("[BlockchainMonitor] transaction verified, completing order",
		"order_id", order.ID,
		"tx_hash", tx.TxHash,
		"paid_amount", paidAmount,
		"order_amount", expected,
		"confirmations", tx.Confirmations,
	)

	return s.fulfillOrder(ctx, order, tx)
}

func resolveOrderDepositAddress(order *dbent.PaymentOrder, fallback string) string {
	if order.CryptoAddress != nil && strings.TrimSpace(*order.CryptoAddress) != "" {
		return strings.TrimSpace(*order.CryptoAddress)
	}
	if order.QrCode != nil && strings.TrimSpace(*order.QrCode) != "" {
		return strings.TrimSpace(strings.SplitN(*order.QrCode, "?", 2)[0])
	}
	return strings.TrimSpace(fallback)
}

// fulfillOrder 通过 HandlePaymentNotification 走正式结算路径（含审计日志、余额充值）
// 规则：充多少入账多少 —— 链上实付金额覆盖订单 amount / pay_amount。
func (s *BlockchainMonitorService) fulfillOrder(ctx context.Context, order *dbent.PaymentOrder, tx *provider.USDTTransactionInfo) error {
	paidAmount := roundTo6Decimals(tx.Amount)
	if paidAmount <= 0 {
		return fmt.Errorf("invalid on-chain amount: %v", tx.Amount)
	}

	upd := s.entClient.PaymentOrder.UpdateOneID(order.ID).
		SetAmount(paidAmount).
		SetPayAmount(paidAmount).
		SetCryptoAmountUsd(paidAmount)
	if tx.TxHash != "" {
		upd.SetCryptoTxHash(tx.TxHash)
	}
	if tx.Confirmations > 0 {
		upd.SetCryptoConfirmations(tx.Confirmations)
	}
	if _, err := upd.Save(ctx); err != nil {
		return fmt.Errorf("update order amounts from chain: %w", err)
	}
	order.Amount = paidAmount
	order.PayAmount = paidAmount

	notification := &payment.PaymentNotification{
		TradeNo: tx.TxHash,
		OrderID: order.OutTradeNo,
		Amount:  paidAmount,
		Status:  payment.NotificationStatusSuccess,
		Metadata: map[string]string{
			"tx_hash":       tx.TxHash,
			"from_address":  tx.FromAddress,
			"confirmations": fmt.Sprintf("%d", tx.Confirmations),
			"paid_amount":   fmt.Sprintf("%.6f", paidAmount),
		},
	}

	providerKey := string(payment.TypeUSDT)
	if err := s.paymentService.HandlePaymentNotification(ctx, notification, providerKey); err != nil {
		return fmt.Errorf("handle payment notification: %w", err)
	}

	return nil
}

// ---- 链上 API 查询 ----

func (s *BlockchainMonitorService) fetchTransaction(
	config *provider.BlockchainMonitorConfig,
	address string,
	expectedAmount float64,
	createdAt time.Time,
) (*provider.USDTTransactionInfo, error) {
	switch config.NetworkID {
	case "TRC20":
		return s.fetchTRC20Transaction(config, address, expectedAmount, createdAt)
	case "ERC20":
		return s.fetchERC20Transaction(config, address, expectedAmount, createdAt)
	}
	return nil, fmt.Errorf("unsupported network: %s", config.NetworkID)
}

type chainTransfer struct {
	TxHash        string
	FromAddress   string
	ToAddress     string
	Amount        float64
	Confirmations int
	Timestamp     time.Time
	Confirmed     bool
}

// pickBestTransfer 优先精确金额，其次最小超额（充多少入多少）
func pickBestTransfer(transfers []chainTransfer, expectedAddress string, expectedAmount float64, createdAt time.Time, requiredConfirms int) *provider.USDTTransactionInfo {
	expected := roundTo6Decimals(expectedAmount)
	cutoff := createdAt.Add(-5 * time.Minute)

	var exact *chainTransfer
	var overpay *chainTransfer
	for i := range transfers {
		tx := &transfers[i]
		if expectedAddress != "" && !strings.EqualFold(tx.ToAddress, expectedAddress) {
			continue
		}
		if tx.Timestamp.Before(cutoff) {
			continue
		}
		amount := roundTo6Decimals(tx.Amount)
		if amount == expected {
			if exact == nil || tx.Timestamp.Before(exact.Timestamp) {
				cp := *tx
				exact = &cp
			}
			continue
		}
		if amount > expected {
			if overpay == nil || amount < roundTo6Decimals(overpay.Amount) || (amount == roundTo6Decimals(overpay.Amount) && tx.Timestamp.Before(overpay.Timestamp)) {
				cp := *tx
				overpay = &cp
			}
		}
	}

	chosen := exact
	if chosen == nil {
		chosen = overpay
	}
	if chosen == nil {
		return nil
	}

	confirmations := chosen.Confirmations
	if chosen.Confirmed && confirmations < 1 {
		confirmations = requiredConfirms
	}

	return &provider.USDTTransactionInfo{
		TxHash:        chosen.TxHash,
		FromAddress:   chosen.FromAddress,
		ToAddress:     chosen.ToAddress,
		Amount:        roundTo6Decimals(chosen.Amount),
		Confirmations: confirmations,
		Timestamp:     chosen.Timestamp,
		Status:        "success",
	}
}

// fetchTRC20Transaction 使用 Tronscan public API（无需 API key）查询 TRC20 USDT 入账交易
func (s *BlockchainMonitorService) fetchTRC20Transaction(
	config *provider.BlockchainMonitorConfig,
	address string,
	expectedAmount float64,
	createdAt time.Time,
) (*provider.USDTTransactionInfo, error) {
	// 实际可用公开接口字段：hash/from/to/amount/block_timestamp/confirmed
	contract := config.ContractAddress
	if contract == "" {
		contract = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	}
	apiURL := fmt.Sprintf(
		"https://apilist.tronscanapi.com/api/transfer/trc20?address=%s&trc20Id=%s&direction=2&limit=50&start=0",
		url.QueryEscape(address),
		url.QueryEscape(contract),
	)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "sub2api-blockchain-monitor/1.0")

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tronscan request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tronscan returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var result struct {
		Total int `json:"total"`
		Data  []struct {
			// 新公开接口字段
			Hash           string `json:"hash"`
			From           string `json:"from"`
			To             string `json:"to"`
			Amount         string `json:"amount"`
			BlockTimestamp int64  `json:"block_timestamp"`
			Confirmed      int    `json:"confirmed"`
			Decimals       int    `json:"decimals"`
			// 兼容旧字段
			TransactionID string `json:"transaction_id"`
			FromAddress   string `json:"from_address"`
			ToAddress     string `json:"to_address"`
			Quant         string `json:"quant"`
			BlockTs       int64  `json:"block_ts"`
			Confirmations int    `json:"confirmations"`
			ConfirmedBool bool   `json:"confirmed_bool"`
		} `json:"data"`
	}

	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parse tronscan response: %w", err)
	}

	transfers := make([]chainTransfer, 0, len(result.Data))
	for _, raw := range result.Data {
		txHash := firstNonEmpty(raw.Hash, raw.TransactionID)
		fromAddr := firstNonEmpty(raw.From, raw.FromAddress)
		toAddr := firstNonEmpty(raw.To, raw.ToAddress)
		amountStr := firstNonEmpty(raw.Amount, raw.Quant)
		tsMs := raw.BlockTimestamp
		if tsMs == 0 {
			tsMs = raw.BlockTs
		}
		decimals := raw.Decimals
		if decimals <= 0 {
			decimals = 6
		}

		var rawAmount float64
		fmt.Sscanf(amountStr, "%f", &rawAmount)
		amount := roundTo6Decimals(rawAmount / math.Pow10(decimals))

		confirmed := raw.Confirmed == 1 || raw.ConfirmedBool
		confirmations := raw.Confirmations
		if confirmed && confirmations < 1 {
			confirmations = config.RequiredConfirms
		}

		transfers = append(transfers, chainTransfer{
			TxHash:        txHash,
			FromAddress:   fromAddr,
			ToAddress:     toAddr,
			Amount:        amount,
			Confirmations: confirmations,
			Timestamp:     time.Unix(tsMs/1000, 0),
			Confirmed:     confirmed,
		})
	}

	return pickBestTransfer(transfers, address, expectedAmount, createdAt, config.RequiredConfirms), nil
}

// fetchERC20Transaction 查询 ERC20 USDT 入账：优先 Blockscout 公开 API，再回退 Etherscan。
func (s *BlockchainMonitorService) fetchERC20Transaction(
	config *provider.BlockchainMonitorConfig,
	address string,
	expectedAmount float64,
	createdAt time.Time,
) (*provider.USDTTransactionInfo, error) {
	if tx, err := s.fetchERC20FromBlockscout(config, address, expectedAmount, createdAt); err == nil && tx != nil {
		return tx, nil
	} else if err != nil {
		slog.Debug("[BlockchainMonitor] blockscout fetch failed, trying etherscan", "error", err)
	}

	if config.BlockchainAPIURL == "" && config.BlockchainAPIKey == "" {
		// Blockscout 已失败且没有 Etherscan 配置
		return nil, fmt.Errorf("ERC20 blockchain API not configured (set USDT_ERC20_API_URL/API_KEY or rely on Blockscout)")
	}
	return s.fetchERC20FromEtherscan(config, address, expectedAmount, createdAt)
}

func (s *BlockchainMonitorService) fetchERC20FromBlockscout(
	config *provider.BlockchainMonitorConfig,
	address string,
	expectedAmount float64,
	createdAt time.Time,
) (*provider.USDTTransactionInfo, error) {
	apiURL := fmt.Sprintf(
		"https://eth.blockscout.com/api/v2/addresses/%s/token-transfers?type=ERC-20&filter=to",
		url.PathEscape(address),
	)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "sub2api-blockchain-monitor/1.0")

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("blockscout request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("blockscout returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var result struct {
		Items []struct {
			TransactionHash string `json:"transaction_hash"`
			Timestamp       string `json:"timestamp"`
			From            struct {
				Hash string `json:"hash"`
			} `json:"from"`
			To struct {
				Hash string `json:"hash"`
			} `json:"to"`
			Total struct {
				Value    string `json:"value"`
				Decimals string `json:"decimals"`
			} `json:"total"`
			Token struct {
				Address string `json:"address_hash"`
				Symbol  string `json:"symbol"`
			} `json:"token"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parse blockscout response: %w", err)
	}

	wantContract := strings.ToLower(strings.TrimSpace(config.ContractAddress))
	transfers := make([]chainTransfer, 0, len(result.Items))
	for _, item := range result.Items {
		tokenAddr := strings.ToLower(strings.TrimSpace(item.Token.Address))
		if wantContract != "" && tokenAddr != "" && tokenAddr != wantContract {
			continue
		}
		if item.Token.Symbol != "" && !strings.EqualFold(item.Token.Symbol, "USDT") {
			continue
		}
		decimals := 6
		fmt.Sscanf(item.Total.Decimals, "%d", &decimals)
		if decimals <= 0 {
			decimals = 6
		}
		var rawAmount float64
		fmt.Sscanf(item.Total.Value, "%f", &rawAmount)
		amount := roundTo6Decimals(rawAmount / math.Pow10(decimals))

		ts, err := time.Parse(time.RFC3339Nano, item.Timestamp)
		if err != nil {
			ts, err = time.Parse(time.RFC3339, item.Timestamp)
			if err != nil {
				continue
			}
		}

		transfers = append(transfers, chainTransfer{
			TxHash:        item.TransactionHash,
			FromAddress:   item.From.Hash,
			ToAddress:     item.To.Hash,
			Amount:        amount,
			Confirmations: config.RequiredConfirms, // Blockscout 列表项默认视为已上链
			Timestamp:     ts.UTC(),
			Confirmed:     true,
		})
	}

	return pickBestTransfer(transfers, address, expectedAmount, createdAt, config.RequiredConfirms), nil
}

func (s *BlockchainMonitorService) fetchERC20FromEtherscan(
	config *provider.BlockchainMonitorConfig,
	address string,
	expectedAmount float64,
	createdAt time.Time,
) (*provider.USDTTransactionInfo, error) {
	base := strings.TrimRight(config.BlockchainAPIURL, "/")
	if base == "" {
		base = "https://api.etherscan.io/v2/api"
	}

	var apiURL string
	if strings.Contains(base, "/v2/api") {
		apiURL = fmt.Sprintf(
			"%s?chainid=1&module=account&action=tokentx&contractaddress=%s&address=%s&page=1&offset=50&sort=desc&apikey=%s",
			base,
			url.QueryEscape(config.ContractAddress),
			url.QueryEscape(address),
			url.QueryEscape(config.BlockchainAPIKey),
		)
	} else {
		apiURL = fmt.Sprintf(
			"%s/api?module=account&action=tokentx&contractaddress=%s&address=%s&sort=desc&apikey=%s",
			base,
			url.QueryEscape(config.ContractAddress),
			url.QueryEscape(address),
			url.QueryEscape(config.BlockchainAPIKey),
		)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("etherscan request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var result struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Result  []struct {
			Hash          string `json:"hash"`
			From          string `json:"from"`
			To            string `json:"to"`
			Value         string `json:"value"`
			TimeStamp     string `json:"timeStamp"`
			Confirmations string `json:"confirmations"`
			TokenDecimal  string `json:"tokenDecimal"`
		} `json:"result"`
	}

	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parse etherscan response: %w", err)
	}
	if result.Status != "1" {
		slog.Debug("[BlockchainMonitor] etherscan non-success", "status", result.Status, "message", result.Message)
		return nil, nil
	}

	transfers := make([]chainTransfer, 0, len(result.Result))
	for _, tx := range result.Result {
		decimals := 6
		fmt.Sscanf(tx.TokenDecimal, "%d", &decimals)
		if decimals <= 0 {
			decimals = 6
		}
		var rawAmount float64
		fmt.Sscanf(tx.Value, "%f", &rawAmount)
		amount := roundTo6Decimals(rawAmount / math.Pow10(decimals))

		var ts int64
		fmt.Sscanf(tx.TimeStamp, "%d", &ts)
		var confirmations int
		fmt.Sscanf(tx.Confirmations, "%d", &confirmations)

		transfers = append(transfers, chainTransfer{
			TxHash:        tx.Hash,
			FromAddress:   tx.From,
			ToAddress:     tx.To,
			Amount:        amount,
			Confirmations: confirmations,
			Timestamp:     time.Unix(ts, 0),
			Confirmed:     confirmations > 0,
		})
	}

	return pickBestTransfer(transfers, address, expectedAmount, createdAt, config.RequiredConfirms), nil
}


// roundTo6Decimals 四舍五入到 6 位小数（USDT 精度）
func roundTo6Decimals(amount float64) float64 {
	return math.Round(amount*1e6) / 1e6
}
