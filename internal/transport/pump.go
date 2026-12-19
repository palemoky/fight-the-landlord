package transport

import (
	"log"
	"time"

	"github.com/gorilla/websocket"

	"github.com/palemoky/fight-the-landlord/internal/logger"
	"github.com/palemoky/fight-the-landlord/internal/protocol"
	"github.com/palemoky/fight-the-landlord/internal/protocol/codec"
	payloadconv "github.com/palemoky/fight-the-landlord/internal/protocol/convert/payload"
)

// readPump 从服务器读取消息
func (c *Client) readPump(conn *websocket.Conn, stop chan struct{}) {
	defer c.handleReadExit()
	// 先通知同一条连接的写协程退出，再处理重连
	defer close(stop)

	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			c.handleReadError(err)
			return
		}

		msg, err := codec.Decode(message)
		if err != nil {
			log.Printf("消息解析错误: %v", err)
			continue
		}

		c.processMessage(msg)
	}
}

func (c *Client) handleReadExit() {
	if r := recover(); r != nil {
		logger.LogPanic(r)
		log.Printf("[PANIC] readPump panic recovered: %v", r)
	}

	// 调用方主动关闭的连接不重连
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return
	}

	// 尝试重连
	if c.ReconnectToken != "" && !c.reconnecting.Load() {
		go c.tryReconnect()
	} else {
		c.Close()
		if c.OnClose != nil {
			c.OnClose()
		}
	}
}

func (c *Client) handleReadError(err error) {
	if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
		if c.OnError != nil {
			c.OnError(err)
		}
	}
}

func (c *Client) processMessage(msg *protocol.Message) {
	isReconnected, swallow := c.handleInternalMessage(msg)
	if swallow {
		return
	}

	// 回调处理
	if c.OnMessage != nil {
		c.OnMessage(msg)
	}

	// 同时发送到 channel
	select {
	case c.receive <- msg:
	default:
	}

	// 重连成功回调放在最后，确保消息已经发送到 channel
	if isReconnected && c.OnReconnect != nil {
		c.OnReconnect()
	}
}

// handleInternalMessage 处理传输层自己关心的消息。
// isReconnected 表示重连已完成；swallow 表示该消息不应再交给上层。
func (c *Client) handleInternalMessage(msg *protocol.Message) (isReconnected, swallow bool) {
	switch msg.Type {
	case protocol.MsgConnected:
		var payload protocol.ConnectedPayload
		if err := payloadconv.DecodePayload(msg.Type, msg.Payload, &payload); err != nil {
			return false, false
		}
		// 重连时新连接也会先收到一份握手身份，那只是临时的：
		// 不能覆盖原来的玩家 ID 和令牌，否则随后发出的重连请求带的就是新身份，
		// 服务端会把它当成一个全新的玩家，房间和牌局都找不回来。
		// 先留着，万一原会话恢复不了再改用它。
		if c.reconnecting.Load() {
			c.pendingIdentity = &payload
			return false, true
		}
		c.PlayerID = payload.PlayerID
		c.PlayerName = payload.PlayerName
		c.ReconnectToken = payload.ReconnectToken
	case protocol.MsgReconnected:
		c.pendingIdentity = nil
		c.reconnecting.Store(false)
		c.reconnectCount = 0
		return true, false
	case protocol.MsgError:
		// 重连被拒（令牌过期、服务端重启等）：原会话回不去了，
		// 改用新连接自己的身份再走一遍重连流程，服务端会把玩家送回大厅。
		if pending := c.pendingIdentity; pending != nil && c.reconnecting.Load() {
			c.pendingIdentity = nil
			c.PlayerID = pending.PlayerID
			c.PlayerName = pending.PlayerName
			c.ReconnectToken = pending.ReconnectToken
			_ = c.Reconnect()
		}
	case protocol.MsgPong:
		var payload protocol.PongPayload
		if err := payloadconv.DecodePayload(msg.Type, msg.Payload, &payload); err == nil {
			latency := time.Now().UnixMilli() - payload.ClientTimestamp
			c.Latency = latency
			if c.OnLatencyUpdate != nil {
				c.OnLatencyUpdate(latency)
			}
		}
	}
	return false, false
}

// writePump 向服务器写入消息
func (c *Client) writePump(conn *websocket.Conn, stop <-chan struct{}) {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		if r := recover(); r != nil {
			logger.LogPanic(r)
			log.Printf("[PANIC] writePump panic recovered: %v", r)
		}
		ticker.Stop()
		_ = conn.Close()
	}()

	for {
		select {
		case message := <-c.send:
			_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := conn.WriteMessage(websocket.BinaryMessage, message); err != nil {
				return
			}

		case <-ticker.C:
			_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}

		case <-stop:
			return

		case <-c.done:
			return
		}
	}
}
