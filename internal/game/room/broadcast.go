package room

import (
	"errors"

	"github.com/palemoky/fight-the-landlord/internal/protocol"
	"github.com/palemoky/fight-the-landlord/internal/protocol/codec"
)

// --- Room 方法 ---

// Broadcast 广播消息给房间内所有玩家
func (r *Room) Broadcast(msg *protocol.Message) {
	for _, player := range r.Players {
		player.Client.SendMessage(msg)
	}
}

// broadcastExcept 广播消息给除指定玩家外的所有玩家
func (r *Room) BroadcastExcept(excludeID string, msg *protocol.Message) {
	for id, player := range r.Players {
		if id != excludeID {
			player.Client.SendMessage(msg)
		}
	}
}

// checkAllReady 检查是否所有玩家都准备好
func (r *Room) checkAllReady() bool {
	if len(r.Players) < 3 {
		return false
	}
	for _, player := range r.Players {
		if !player.Ready {
			return false
		}
	}
	return true
}

// PlayerInfoSnapshot 在读锁下取指定玩家和全体玩家的信息，供未持有房间锁的调用方使用。
func (r *Room) PlayerInfoSnapshot(playerID string) (self protocol.PlayerInfo, all []protocol.PlayerInfo) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.GetPlayerInfo(playerID), r.GetAllPlayersInfo()
}

// GetPlayerInfo 获取玩家信息（调用者须持有房间锁）；玩家不在房间时返回零值。
func (r *Room) GetPlayerInfo(playerID string) protocol.PlayerInfo {
	player, ok := r.Players[playerID]
	if !ok {
		return protocol.PlayerInfo{}
	}
	cardsCount := 0
	// 游戏会话由外部调用方管理，此处暂不传入
	return protocol.PlayerInfo{
		ID:         player.Client.GetID(),
		Name:       player.Client.GetName(),
		Seat:       player.Seat,
		Ready:      player.Ready,
		IsLandlord: player.IsLandlord,
		CardsCount: cardsCount,
		IsBot:      player.Client.IsBot(),
	}
}

// GetAllPlayersInfo 获取所有玩家信息（调用者须持有房间锁）
func (r *Room) GetAllPlayersInfo() []protocol.PlayerInfo {
	infos := make([]protocol.PlayerInfo, 0, len(r.Players))
	for _, id := range r.PlayerOrder {
		infos = append(infos, r.GetPlayerInfo(id))
	}
	return infos
}

// StartGame 准备开始游戏（不创建GameSession，由外部管理）
// 注意：调用者负责保存到 Redis
func (r *Room) StartGame() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.startGameLocked()
}

// startGameLocked 开始游戏（调用者已持有锁时使用）
func (r *Room) startGameLocked() error {
	if r.State != RoomStateWaiting || len(r.Players) < 3 {
		return errors.New("cannot start game: room not ready or not enough players")
	}

	r.State = RoomStateReady

	// 广播游戏开始
	r.Broadcast(codec.MustNewMessage(protocol.MsgGameStart, protocol.GameStartPayload{
		Players: r.GetAllPlayersInfo(),
	}))

	return nil
}
