package server

import (
	"encoding/json"
	"log"
	"net/http"

	"github.com/palemoky/fight-the-landlord/internal/protocol"
	"github.com/palemoky/fight-the-landlord/internal/protocol/codec"
	"github.com/palemoky/fight-the-landlord/internal/types"
)

// handleWebSocket 处理 WebSocket 连接
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	// 获取真实客户端IP
	clientIP := s.ipResolver.Resolve(r)

	// 维护模式检查（最优先）
	if s.IsMaintenanceMode() {
		log.Printf("🔧 维护模式，拒绝新连接: %s", clientIP)
		http.Error(w, "Server is under maintenance, please try again later",
			http.StatusServiceUnavailable)
		return
	}

	// 连接数限制检查
	// 名额要占到连接断开为止；握手阶段失败则在本函数返回时归还。
	handedOff := false
	select {
	case s.semaphore <- struct{}{}:
		defer func() {
			if !handedOff {
				<-s.semaphore
			}
		}()
	default:
		log.Printf("🚫 达到最大连接数限制 (%d), IP: %s", s.maxConnections, clientIP)
		http.Error(w, "Server Full", http.StatusServiceUnavailable)
		return
	}

	// IP 过滤检查
	if !s.ipFilter.IsAllowed(clientIP) {
		log.Printf("🚫 IP %s 被过滤器拒绝", clientIP)
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	// 来源验证
	if !s.originChecker.Check(r) {
		log.Printf("🚫 来源验证失败: %s (IP: %s)", r.Header.Get("Origin"), clientIP)
		http.Error(w, "Origin not allowed", http.StatusForbidden)
		return
	}

	// 速率限制检查
	if !s.rateLimiter.Allow(clientIP) {
		log.Printf("🚫 IP %s 请求过于频繁", clientIP)
		http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("WebSocket 升级失败: %v", err)
		return
	}

	// 创建客户端
	client := NewClient(s, conn)
	client.IP = clientIP // 记录客户端 IP
	// 连接数名额交给客户端，由 ReadPump 退出时归还
	client.onDisconnect = func() { <-s.semaphore }
	handedOff = true
	s.registerClient(client)

	// 创建会话
	session := s.sessionManager.CreateSession(client.ID, client.Name)

	// 发送连接成功消息（包含重连令牌）
	client.SendMessage(codec.MustNewMessage(protocol.MsgConnected, protocol.ConnectedPayload{
		PlayerID:       client.ID,
		PlayerName:     client.Name,
		ReconnectToken: session.ReconnectToken,
	}))

	log.Printf("✅ 玩家 %s (%s) 已连接", client.Name, client.ID)

	// 启动客户端读写协程
	go client.ReadPump()
	go client.WritePump()
}

// handleHealth 健康检查接口
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

// handleVersion 版本接口，向客户端公布服务端版本及其要求的最低客户端版本。
//
// 客户端启动时据此判断是否需要强制升级，使升级策略由服务端集中控制。
func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	resp := struct {
		ServerVersion    string `json:"server_version"`
		MinClientVersion string `json:"min_client_version"`
	}{
		ServerVersion:    Version,
		MinClientVersion: s.config.Server.MinClientVersion,
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("⚠️  写入版本响应失败: %v", err)
	}
}

// registerClient 注册客户端
func (s *Server) registerClient(client *Client) {
	s.clientsMu.Lock()
	defer s.clientsMu.Unlock()
	s.clients[client.ID] = client
}

// unregisterClient 注销客户端，返回该连接注销前是否仍是其 ID 的当前连接。
//
// 断线重连时新连接会接管旧连接的 ID；旧连接随后断开时不能把新连接的注册删掉，
// 因此只在映射里登记的确实是这个连接时才删除。
func (s *Server) unregisterClient(client *Client) bool {
	s.clientsMu.Lock()
	defer s.clientsMu.Unlock()

	id := client.GetID()
	if s.clients[id] != client {
		return false
	}
	delete(s.clients, id)
	log.Printf("❌ 玩家 %s (%s) 已断开", client.GetName(), id)
	return true
}

// clearRateLimits 释放按客户端 ID 记录的限流状态，避免记录随连接数无限增长。
func (s *Server) clearRateLimits(clientID string) {
	s.messageLimiter.ClearRateLimit(clientID)
	s.chatLimiter.ClearRateLimit(clientID)
}

// Interface implementations for types.ServerInterface

func (s *Server) GetClientByID(id string) types.ClientInterface {
	s.clientsMu.RLock()
	defer s.clientsMu.RUnlock()
	// 不能直接返回 s.clients[id]：未命中时那是一个带类型的 nil 指针，
	// 装进接口后与 nil 比较为 false。
	if c, ok := s.clients[id]; ok {
		return c
	}
	return nil
}

// RebindClient 让一条新连接接管已有会话的身份（断线重连）。
//
// 新连接放弃握手时分配的临时 ID，改用原会话的 playerID / playerName，
// 这样房间和对局里按玩家 ID 记录的状态才能对上。若原连接尚未断开则将其关闭。
func (s *Server) RebindClient(client types.ClientInterface, playerID, playerName string) {
	c, ok := client.(*Client)
	if !ok {
		return
	}

	s.clientsMu.Lock()
	tempID := c.GetID()
	old := s.clients[playerID]
	if s.clients[tempID] == c {
		delete(s.clients, tempID)
	}
	c.setIdentity(playerID, playerName)
	s.clients[playerID] = c
	s.clientsMu.Unlock()

	if tempID != playerID {
		s.clearRateLimits(tempID)
	}
	if old != nil && old != c {
		old.Close()
	}
}
