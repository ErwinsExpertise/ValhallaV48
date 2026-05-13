package channel

import (
	"database/sql"
	"encoding/binary"
	"fmt"
	"log"
	"math"
	"math/rand"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Hucaru/Valhalla/common"
	"github.com/Hucaru/Valhalla/common/opcode"
	"github.com/Hucaru/Valhalla/constant"
	"github.com/Hucaru/Valhalla/constant/skill"
	"github.com/Hucaru/Valhalla/internal"
	"github.com/Hucaru/Valhalla/mnet"
	"github.com/Hucaru/Valhalla/mpacket"
	"github.com/Hucaru/Valhalla/nx"
	"github.com/prometheus/client_golang/prometheus"
)

// Prometheus metrics for packet observability
var (
	packetsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "channel_packets_total",
			Help: "Total number of received packets by opcode",
		},
		[]string{"opcode"},
	)
	unknownPacketsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "channel_packets_unknown_total",
			Help: "Total number of unknown/unhandled packets",
		},
	)
)

const attackDamageDebug = false

const (
	duplicateAttackPacketGapMS int64 = 15
)

func logAttackApplied(kind string, skillID int32, attacks []attackInfo) {
	if !attackDamageDebug {
		return
	}
	for idx, at := range attacks {
		log.Printf("attack-apply kind=%s targetIndex=%d skill=%d spawn=%d hitCount=%d damages=%v crit=%v", kind, idx, skillID, at.spawnID, len(at.damages), at.damages, at.isCritical)
	}
}

func applyMagicGuardDamage(damage, currentMP, absorbPercent int32) (hpDamage, mpDamage int32) {
	if damage <= 0 || currentMP <= 0 || absorbPercent <= 0 {
		return damage, 0
	}

	mpDamage = (damage * absorbPercent) / 100
	if mpDamage <= 0 {
		return damage, 0
	}
	if mpDamage > currentMP {
		mpDamage = currentMP
	}

	hpDamage = damage - mpDamage
	if hpDamage < 0 {
		hpDamage = 0
	}

	return hpDamage, mpDamage
}

func shouldRejectAttackPacket(player *Player, recvTime int64, clientTick int32) (string, bool) {
	if player == nil || player.hp == 0 {
		return "dead_or_missing_player", true
	}

	if clientTick != 0 {
		if player.lastAttackClientTick == clientTick {
			return "duplicate_client_tick", true
		}
		if player.lastAttackClientTick != 0 && clientTick < player.lastAttackClientTick {
			return "stale_client_tick", true
		}
	}

	if clientTick == 0 && recvTime-player.lastAttackPacketTime >= 0 && recvTime-player.lastAttackPacketTime < duplicateAttackPacketGapMS {
		return "duplicate_attack_burst", true
	}

	return "", false
}

func init() {
	prometheus.MustRegister(packetsTotal, unknownPacketsTotal)
}

func (server *Server) shouldLogUnknownClientPacket(conn mnet.Client) bool {
	_, err := server.players.GetFromConn(conn)
	return err == nil
}

func (server *Server) HandleClientPacket(conn mnet.Client, reader mpacket.Reader) {
	// Read opcode first for logging/metrics and to make panic logs useful
	op := reader.ReadInt16()
	packetsTotal.WithLabelValues(fmt.Sprintf("%d", op)).Inc()

	// Panic guard per packet to avoid dropping the connection loop on handler bugs
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic in HandleClientPacket op=%d: %v", op, r)
			log.Println(string(debug.Stack()))
		}
	}()

	switch op {
	case opcode.RecvPing:
		server.playerPing(conn, reader)
	case opcode.RecvClientMigrate:
		server.playerConnect(conn, reader)
	case opcode.RecvChannelChangeChannel:
		server.playerChangeChannel(conn, reader)
	case opcode.RecvChannelUserPortal:
		// This opcode is used for revival UI as well.
		server.playerUsePortal(conn, reader)
	case opcode.RecvChannelScriptedPortal:
		server.playerUseScriptedPortal(conn, reader)
	case opcode.RecvChannelTeleportRock:
		server.playerTeleportRockOperation(conn, reader)
	case opcode.RecvChannelEnterCashShop:
		server.playerEnterCashShop(conn, reader)
	case opcode.RecvChannelPlayerMovement:
		server.playerMovement(conn, reader)
	case opcode.RecvChannelPlayerStand:
		server.playerStand(conn, reader)
	case opcode.RecvChannelPetFood:
		server.playerPetFood(conn, reader)
	case opcode.RecvChannelInvUseCashItem:
		server.playerUseCash(conn, reader)
	case opcode.RecvChannelPlayerUseChair:
		server.playerUseChair(conn, reader)
	case opcode.RecvChannelMeleeSkill:
		server.playerMeleeSkill(conn, reader)
	case opcode.RecvChannelRangedSkill:
		server.playerRangedSkill(conn, reader)
	case opcode.RecvChannelMagicSkill:
		server.playerMagicSkill(conn, reader)
	case opcode.RecvChannelDmgRecv:
		server.playerTakeDamage(conn, reader)
	case opcode.RecvChannelPlayerSendAllChat:
		server.chatSendAll(conn, reader)
	case opcode.RecvChannelGroupChat:
		server.chatGroup(conn, reader)
	case opcode.RecvChannelSlashCommands:
		server.chatSlashCommand(conn, reader)
	case opcode.RecvChannelCharacterUIWindow:
		server.roomWindow(conn, reader)
	case opcode.RecvChannelEmote:
		server.playerEmote(conn, reader)
	case opcode.RecvChannelNpcDialogue:
		server.npcChatStart(conn, reader)
	case opcode.RecvChannelNpcDialogueContinue:
		server.npcChatContinue(conn, reader)
	case opcode.RecvChannelNpcShop:
		server.npcShop(conn, reader)
	case opcode.RecvChannelEntrustedShop:
		server.playerEntrustedShop(conn, reader)
	case opcode.RecvChannelInvMoveItem:
		server.playerMoveInventoryItem(conn, reader)
	case opcode.RecvChannelPlayerDropMesos:
		server.playerDropMesos(conn, reader)
	case opcode.RecvChannelPlayerFame:
		server.playerFame(conn, reader)
	case opcode.RecvChannelInvUseItem:
		server.playerUseInventoryItem(conn, reader)
	case opcode.RecvChannelClientTick3A:
		server.playerClientTick3A(conn, reader)
	case opcode.RecvChannelNearestTown:
		// Return Scroll / Nearest Town Scroll
		server.playerUseReturnScroll(conn, reader)
	case opcode.RecvChannelUseScroll:
		server.playerUseScroll(conn, reader)
	case opcode.RecvChannelPlayerPickup:
		server.playerPickupItem(conn, reader)
	case opcode.RecvChannelAddStatPoint:
		server.playerAddStatPoint(conn, reader)
	case opcode.RecvChannelPassiveRegen:
		server.playerPassiveRegen(conn, reader)
	case opcode.RecvChannelAddSkillPoint:
		server.playerAddSkillPoint(conn, reader)
	case opcode.RecvChannelSpecialSkill:
		server.playerSpecialSkill(conn, reader)
	case opcode.RecvChannelRequestBuffCancel:
		server.playerStopSkill(conn, reader)
	case opcode.RecvChannelPrepareSkill:
		server.playerPrepareSkill(conn, reader)
	case opcode.RecvChannelCharacterInfo:
		server.playerRequestAvatarInfoWindow(conn, reader)
	case opcode.RecvChannelLieDetectorResult:
	case opcode.RecvChannelPartyInfo:
		server.playerPartyInfo(conn, reader)
	case opcode.RecvChannelGuildManagement:
		server.guildManagement(conn, reader)
	case opcode.RecvChannelGuildReject:
		server.guildInviteResult(conn, reader)
	case opcode.RecvChannelBuddyOperation:
		server.playerBuddyOperation(conn, reader)
	case opcode.RecvChannelUseMysticDoor:
		server.playerUseMysticDoor(conn, reader)
	case opcode.RecvChannelMobControl:
		server.mobControl(conn, reader)
	case opcode.RecvChannelDistance:
		server.mobDistance(conn, reader)
	case opcode.RecvChannelMobHitByObstacle:
		server.mobHitByObstacle(conn, reader)
	case opcode.RecvChannelMobHitByMob:
		server.mobHitByMob(conn, reader)
	case opcode.RecvChannelMobSelfDestruct, opcode.RecvChannelMobExplode:
		server.mobSelfDestruct(conn, reader)
	case opcode.RecvChannelMobApplyCtrl:
		server.mobApplyCtrl(conn, reader)
	case opcode.RecvChannelNpcMovement:
		server.npcMovement(conn, reader)
	case opcode.RecvChannelBoatMap:
		// [mapID int32][? byte]
	case opcode.RecvChannelAcknowledgeBuff:
		server.playerPing(conn, reader)
	case opcode.RecvChannelCancelBuff, opcode.RecvChannelSyncBuff:
		server.playerCancelBuff(conn, reader)
	case opcode.RecvChannelQuestOperation:
		server.playerQuestOperation(conn, reader)
	case opcode.RecvChannelSummonAck:
		server.playerPing(conn, reader)
	case opcode.RecvChannelSummonMove:
		server.playerSummonMove(conn, reader)
	case opcode.RecvChannelSummonAttack:
		server.playerSummonAttack(conn, reader)
	case opcode.RecvChannelSummonDamage:
		server.playerSummonDamage(conn, reader)
	case opcode.RecvChannelReactorHit:
		server.playerHitReactor(conn, reader)
	case opcode.RecvChannelNpcStorage:
		server.playerUseStorage(conn, reader)
	case opcode.RecvChannelStoreBank:
		server.playerUseStoreBank(conn, reader)
	case opcode.RecvChannelMessenger:
		server.playerHandleMessenger(conn, reader)
	case opcode.RecvChannelPetSpawn:
		server.playerPetSpawn(conn, reader)
	case opcode.RecvChannelPetMove:
		server.playerPetMove(conn, reader)
	case opcode.RecvChannelPetAction:
		server.playerPetAction(conn, reader)
	case opcode.RecvChannelPetInteraction:
		server.playerPetInteraction(conn, reader)
	case opcode.RecvChannelPetLoot:
		server.playerPetLoot(conn, reader)
	case opcode.RecvChannelPetAutoPot:
		server.playerPetAutoPot(conn, reader)
	case opcode.RecvChannelRingAction:
		server.playerRingAction(conn, reader)
	case opcode.RecvChannelWeddingAction:
		server.playerWeddingAction(conn, reader)
	case opcode.RecvChannelWeddingTalk:
		server.playerWeddingTalk(conn, reader)
	case opcode.RecvChannelUseSack:
		server.playerUseSack(conn, reader)
	case opcode.RecvChannelQuickSlot:
		server.playerQuickslotKeyMappedModified(conn, reader)
	default:
		unknownPacketsTotal.Inc()
		// Let's send a no change to make sure characters aren't stuck on unknown packets
		conn.Send(packetPlayerNoChange())
		if server.shouldLogUnknownClientPacket(conn) {
			log.Println("[CHANNEL] UNKNOWN CLIENT PACKET(", op, "):", reader)
		}
	}
}

func (server *Server) playerConnect(conn mnet.Client, reader mpacket.Reader) {
	charID := reader.ReadInt32()
	clientIP := common.RemoteIPFromConn(conn)

	pending, err := common.ConsumePendingMigration(charID, common.MigrationTypeChannel, int(server.id), clientIP)
	if err != nil {
		log.Println("playerConnect pending migration validation failed:", err)
		return
	}

	// Fetch channelID, migrationID and accountID in a single query
	var (
		migrationID byte
		channelID   int8
		accountID   int32
	)
	err = common.DB.QueryRow(
		"SELECT channelID, migrationID, accountID FROM characters WHERE ID=?",
		charID,
	).Scan(&channelID, &migrationID, &accountID)
	if err != nil {
		log.Println("playerConnect query error:", err)
		return
	}

	if migrationID != server.id || accountID != pending.AccountID {
		// Not for this server; silently ignore to avoid leaking info
		common.DeletePendingMigrationForCharacter(charID)
		return
	}

	conn.SetAccountID(accountID)

	var adminLevel int
	err = common.DB.QueryRow("SELECT adminLevel FROM accounts WHERE accountID=?", conn.GetAccountID()).Scan(&adminLevel)

	if err != nil {
		log.Println(err)
		return
	}

	conn.SetAdminLevel(adminLevel)

	_, err = common.DB.Exec("UPDATE characters SET migrationID=? WHERE ID=?", -1, charID)

	if err != nil {
		log.Println(err)
		return
	}

	_, err = common.DB.Exec("UPDATE characters SET channelID=? WHERE ID=?", server.id, charID)

	if err != nil {
		log.Println(err)
		return
	}

	plr := LoadPlayerFromID(charID, conn)
	plr.server = server
	plr.rates = &server.rates
	plr.petConsumeLoadedAt = time.Now()
	plr.restoreActivePetFromCashInventory()
	expiredItems := plr.cleanupExpiredInventoryItems(time.Now(), false)

	server.players.Add(&plr)

	conn.Send(packetPlayerEnterGame(plr, int32(server.id)))
	conn.Send(packetFuncKeyMappedInit(plr.funcKeyMap))
	conn.Send(packetPetKeyMappedInit(plr.petConsumeItemID, plr.petConsumeMPItemID))
	conn.Send(packetMessageScrollingHeader(server.header))
	for _, name := range expiredItems {
		conn.Send(packetMessageRedText(fmt.Sprintf("%s has expired and removed from your inventory", name)))
	}

	field, ok := server.fields[plr.mapID]
	if !ok {
		log.Printf("playerConnect: field %d not found for player %d", plr.mapID, plr.ID)
		return
	}

	inst, err := field.getInstance(0)
	if err != nil {
		log.Printf("playerConnect: unable to get instance 0 for map %d: %v", plr.mapID, err)
		return
	}

	newPlr, err := server.players.GetFromConn(conn)
	if err != nil {
		log.Println(err)
		return
	}

	newPlr.pos = inst.fhHist.getFinalPosition(newPos(newPlr.pos.x, newPlr.pos.y, 0))

	for _, party := range server.parties {
		if party.addExistingPlayer(newPlr) {
			break
		}
	}

	newPlr.sendBuddyList()
	newPlr.UpdatePartyInfo = func(partyID, playerID, job, level, mapID int32, name string) {
		server.world.Send(internal.PacketChannelPartyUpdateInfo(partyID, playerID, job, level, mapID, name))
	}

	var guildID sql.NullInt32
	err = common.DB.QueryRow("SELECT guildID FROM characters WHERE ID=?", newPlr.ID).Scan(&guildID)
	if err != nil {
		log.Println(err)
		return
	}

	if guildID.Valid {
		if guild, ok := server.guilds[guildID.Int32]; ok {
			newPlr.guild = guild
		} else if guild, err := loadGuildFromDb(guildID.Int32, &server.players); err == nil {
			server.guilds[guildID.Int32] = guild
			newPlr.guild = guild
		} else {
			log.Printf("playerConnect: failed loading guild %d: %v", guildID.Int32, err)
		}
	} else {
		rows, err := common.DB.Query("SELECT guildID, inviter FROM guild_invites WHERE playerID=?", newPlr.ID)
		if err != nil {
			log.Println(err)
			return
		}
		defer rows.Close()

		for rows.Next() {
			var inviteGuildID int32
			var inviter string
			if err := rows.Scan(&inviteGuildID, &inviter); err != nil {
				log.Println(err)
				continue
			}
			newPlr.Send(packetGuildInviteCard(inviteGuildID, inviter))
		}
	}

	if err = inst.addPlayer(newPlr); err != nil {
		log.Println(err)
		return
	}

	newPlr.loadAndApplyBuffSnapshot()
	if newPlr.buffs != nil {
		newPlr.buffs.plr.inst = newPlr.inst
		newPlr.buffs.AuditAndExpireStaleBuffs()
		newPlr.buffs.broadcastCurrentRemoteBuffs()
	}

	for _, q := range newPlr.quests.inProgressList() {
		if newPlr.quests.mobKills[q.id] == nil {
			continue
		}
		questData, err := nx.GetQuest(q.id)
		if err != nil {
			continue
		}
		newPlr.Send(packetQuestUpdateMobKills(q.id, newPlr.buildQuestKillString(questData)))
	}
	newPlr.refreshQuestCompletionNotifications(true)

	common.MetricsGauges["player_count"].With(prometheus.Labels{"channel": strconv.Itoa(int(server.id)), "world": server.worldName}).Inc()
	server.world.Send(internal.PacketChannelPopUpdate(server.id, int16(server.players.count())))

	guildIDValue := int32(0)
	if guildID.Valid {
		guildIDValue = guildID.Int32
	}
	server.world.Send(internal.PacketChannelPlayerConnected(plr.ID, plr.Name, server.id, channelID > -1, newPlr.mapID, guildIDValue))
	log.Printf("[CHANNEL %d] consumed migration account=%d char=%d ip=%s", server.id, pending.AccountID, pending.CharacterID, clientIP)
}

func (server *Server) startChannelMigrationAsync(conn mnet.Client, player *Player, channelID byte, ip []byte, port int16) {
	if player == nil {
		return
	}
	accountID := player.accountID
	playerID := player.ID
	playerName := player.Name
	worldID := player.worldID
	clientIP := common.RemoteIPFromConn(conn)
	guildID := int32(0)
	if player.guild != nil {
		guildID = player.guild.id
	}

	go func() {
		if _, err := common.DB.Exec("UPDATE characters SET migrationID=? WHERE ID=?", channelID, playerID); err != nil {
			server.post(func() {
				delete(server.migrating, conn)
				log.Println(err)
			})
			return
		}

		pending, err := common.CreatePendingMigration(accountID, playerID, worldID, common.MigrationTypeChannel, int(channelID), clientIP, 30*time.Second)
		if err != nil {
			go func() {
				_, _ = common.DB.Exec("UPDATE characters SET migrationID=? WHERE ID=?", -1, playerID)
			}()
			server.post(func() {
				delete(server.migrating, conn)
				log.Println("playerChangeChannel pending migration create failed:", err)
			})
			return
		}

		server.post(func() {
			if !server.migrating[conn] {
				go func() {
					common.DeletePendingMigrationForCharacter(playerID)
					_, _ = common.DB.Exec("UPDATE characters SET migrationID=? WHERE ID=?", -1, playerID)
					_, _ = common.DB.Exec("UPDATE characters SET channelID=? WHERE ID=?", -1, playerID)
					common.DeletePendingMigrationsForAccount(accountID)
					_, _ = common.DB.Exec("UPDATE accounts SET isLogedIn=0 WHERE accountID=?", accountID)
					if server != nil && server.world != nil {
						server.world.Send(internal.PacketChannelPlayerDisconnect(playerID, playerName, guildID))
					}
				}()
				return
			}

			log.Printf("[CHANNEL %d] created migration account=%d char=%d targetChannel=%d nonce=%s ip=%s", server.id, pending.AccountID, pending.CharacterID, channelID, pending.Nonce, pending.ClientIP)
			conn.Send(packetChangeChannel(ip, port))
		})
	}()
}

func (server *Server) startCashShopMigrationAsync(conn mnet.Client, player *Player) {
	if player == nil {
		return
	}
	accountID := player.accountID
	playerID := player.ID
	playerName := player.Name
	worldID := player.worldID
	clientIP := common.RemoteIPFromConn(conn)
	guildID := int32(0)
	if player.guild != nil {
		guildID = player.guild.id
	}

	go func() {
		if _, err := common.DB.Exec("UPDATE characters SET migrationID=?, previousChannelID=?, inCashShop=1 WHERE ID=?", 50, server.id, playerID); err != nil {
			server.post(func() {
				delete(server.migrating, conn)
				log.Println(err)
			})
			return
		}

		pending, err := common.CreatePendingMigration(accountID, playerID, worldID, common.MigrationTypeCashShop, 50, clientIP, 30*time.Second)
		if err != nil {
			go func() {
				_, _ = common.DB.Exec("UPDATE characters SET migrationID=?, inCashShop=0 WHERE ID=?", -1, playerID)
			}()
			server.post(func() {
				delete(server.migrating, conn)
				log.Println("playerEnterCashShop pending migration create failed:", err)
			})
			return
		}

		server.post(func() {
			if !server.migrating[conn] {
				go func() {
					common.DeletePendingMigrationForCharacter(playerID)
					_, _ = common.DB.Exec("UPDATE characters SET migrationID=?, inCashShop=0 WHERE ID=?", -1, playerID)
					_, _ = common.DB.Exec("UPDATE characters SET channelID=? WHERE ID=?", -1, playerID)
					common.DeletePendingMigrationsForAccount(accountID)
					_, _ = common.DB.Exec("UPDATE accounts SET isLogedIn=0 WHERE accountID=?", accountID)
					if server != nil && server.world != nil {
						server.world.Send(internal.PacketChannelPlayerDisconnect(playerID, playerName, guildID))
					}
				}()
				return
			}

			log.Printf("[CHANNEL %d] created cashshop migration account=%d char=%d nonce=%s ip=%s", server.id, pending.AccountID, pending.CharacterID, pending.Nonce, pending.ClientIP)
			conn.Send(packetChangeChannel(server.cashShop.IP, server.cashShop.Port))
		})
	}()
}

func (server *Server) playerChangeChannel(conn mnet.Client, reader mpacket.Reader) {
	id := reader.ReadByte()

	server.migrating[conn] = true
	player, err := server.players.GetFromConn(conn)
	if err != nil {
		log.Println("Unable to get Player from connection", conn)
		return
	}

	// Expire Summon Buffs
	player.expireSummons()
	server.removeSummonsFromField(player)
	player.saveBuffSnapshot()

	if player.event != nil && player.event.playerLeaveEventCallback != nil {
		player.event.playerLeaveEventCallback(scriptPlayerWrapper{plr: player, server: server})
	}

	if int(id) < len(server.channels) {
		if server.channels[id].Port == 0 {
			delete(server.migrating, conn)
			conn.Send(packetCannotChangeChannel())
		} else {
			server.startChannelMigrationAsync(conn, player, id, server.channels[id].IP, server.channels[id].Port)
		}
	}
}

func (server Server) playerMovement(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		log.Println("Unable to get Player from connection", conn)
		return
	}
	if plr.preparedSkillID == int32(skill.Chakra) {
		plr.clearPreparedSkill()
	}

	plr.lastMovementPacketTime = reader.Time

	portalCount := reader.ReadByte()
	if plr.portalCount != portalCount {
		plr.portalCount = portalCount
	}

	moveData, finalData, _, _, valid := parseMovement(reader)

	if !valid {
		log.Println("invalid playerMovement data alignment")
	}

	if !moveData.validateChar(plr) {
		plr.Send(packetPlayerNoChange())
		return
	}

	if server.ac != nil && len(moveData.frags) > 0 && finalData.mType != movementType.normalMovement {
		firstFrag := moveData.frags[0]
		lastFrag := moveData.frags[len(moveData.frags)-1]

		dx := float64(lastFrag.x - firstFrag.x)
		dy := float64(lastFrag.y - firstFrag.y)
		distance := math.Sqrt(dx*dx + dy*dy)
		server.ac.LogMovementViolation(plr.accountID, int16(distance), finalData.mType)
	}

	moveBytes := generateMovementBytes(moveData)

	plr.UpdateMovement(finalData)

	if plr.inst == nil {
		plr.Send(packetPlayerNoChange())
		return
	}

	field, ok := server.fields[plr.mapID]

	if !ok {
		plr.Send(packetPlayerNoChange())
		return
	}

	inst, err := field.getInstance(plr.inst.id)

	if err != nil {
		plr.Send(packetPlayerNoChange())
		return
	}

	inst.movePlayer(plr.ID, moveBytes, plr)
}

func (server Server) playerEmote(conn mnet.Client, reader mpacket.Reader) {
	emote := reader.ReadInt32()

	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		return
	}

	field, ok := server.fields[plr.mapID]

	if !ok {
		return
	}

	if plr.inst == nil {
		return
	}

	inst, err := field.getInstance(plr.inst.id)

	if err != nil {
		return
	}

	inst.sendExcept(packetPlayerEmoticon(plr.ID, emote), plr.Conn)
}

func (server Server) playerUseMysticDoor(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	requestedOwnerID := reader.ReadInt32()
	_ = reader.ReadByte()

	if plr.inst == nil {
		plr.Send(packetPlayerNoChange())
		return
	}

	var (
		nearestDoor *mysticDoorInfo
		ownerID     int32
		minDist     int32 = 1<<30 - 1
	)
	if requestedOwnerID != 0 {
		if door, ok := plr.inst.mysticDoors[requestedOwnerID]; ok {
			nearestDoor = door
			ownerID = requestedOwnerID
		}
	}
	if nearestDoor == nil {
		for oid, door := range plr.inst.mysticDoors {
			dx := int32(plr.pos.x) - int32(door.pos.x)
			dy := int32(plr.pos.y) - int32(door.pos.y)
			dist := dx*dx + dy*dy
			if dist < minDist {
				minDist = dist
				nearestDoor = door
				ownerID = oid
			}
		}
	}

	if nearestDoor == nil {
		plr.Send(packetPlayerNoChange())
		return
	}

	authorized := plr.ID == ownerID
	if !authorized && plr.party != nil {
		for _, pid := range plr.party.PlayerID {
			if pid == ownerID {
				authorized = true
				break
			}
		}
	}
	if !authorized {
		plr.Send(packetPlayerNoChange())
		return
	}

	if nearestDoor.townPortal {
		// Town -> Source
		destMapID := nearestDoor.destMapID
		destField, ok := server.fields[destMapID]
		if !ok {
			plr.Send(packetPlayerNoChange())
			return
		}

		var (
			dstInst       *fieldInstance
			destPortalIdx int
		)
		for instID := 0; instID < len(destField.instances); instID++ {
			if inst, err := destField.getInstance(instID); err == nil {
				if doorData, exists := inst.mysticDoors[ownerID]; exists && !doorData.townPortal {
					dstInst = inst
					destPortalIdx = doorData.portalIndex
					break
				}
			}
		}
		if dstInst == nil {
			plr.Send(packetPlayerNoChange())
			return
		}
		if destPortalIdx < 0 || destPortalIdx >= len(dstInst.portals) {
			plr.Send(packetPlayerNoChange())
			return
		}
		dstPortal := dstInst.portals[destPortalIdx]
		if err := server.warpPlayer(plr, destField, dstPortal, true); err != nil {
			plr.Send(packetPlayerNoChange())
			return
		}
	} else {
		destMapID := nearestDoor.destMapID
		destField, ok := server.fields[destMapID]
		if !ok {
			plr.Send(packetPlayerNoChange())
			return
		}

		dstInst, err2 := destField.getInstance(0)
		if err2 != nil {
			plr.Send(packetPlayerNoChange())
			return
		}
		townDoor, ok := dstInst.mysticDoors[ownerID]
		if !ok || !townDoor.townPortal {
			plr.Send(packetPlayerNoChange())
			return
		}
		destPortalIdx := townDoor.portalIndex
		if destPortalIdx < 0 || destPortalIdx >= len(dstInst.portals) {
			plr.Send(packetPlayerNoChange())
			return
		}
		dstPortal := dstInst.portals[destPortalIdx]
		if err := server.warpPlayer(plr, destField, dstPortal, true); err != nil {
			plr.Send(packetPlayerNoChange())
			return
		}
	}
}

func (server Server) playerAddStatPoint(conn mnet.Client, reader mpacket.Reader) {
	player, err := server.players.GetFromConn(conn)

	if err != nil {
		return
	}

	_ = reader.ReadInt32() // v48 client sends a leading tick/unknown int before the stat mask

	if player.ap > 0 {
		player.giveAP(-1)
	}

	statID := reader.ReadInt32()

	switch statID {
	case constant.StrID:
		player.giveStr(1)
	case constant.DexID:
		player.giveDex(1)
	case constant.IntID:
		player.giveInt(1)
	case constant.LukID:
		player.giveLuk(1)
	case constant.MaxHpID:
		// Calculate HP gain based on job
		hpGain := player.getHPGainForJob()
		// Apply passive skill bonus
		hpGain += player.getPassiveHPBonus(false)
		player.giveMaxHP(hpGain)
	case constant.MaxMpID:
		// Calculate MP gain based on job and INT
		mpGain := player.getMPGainForJob()
		// Apply passive skill bonus
		mpGain += player.getPassiveMPBonus(false)
		player.giveMaxMP(mpGain)
	default:
		fmt.Println("unknown stat ID:", statID)
	}
}

func (server Server) playerRequestAvatarInfoWindow(conn mnet.Client, reader mpacket.Reader) {
	_ = reader.ReadInt32() // leading tick/unknown int
	plr, err := server.players.GetFromID(reader.ReadInt32())

	if err != nil {
		return
	}

	conn.Send(packetPlayerAvatarSummaryWindow(plr.ID, *plr))
}

func (server Server) playerPetFood(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	_ = reader.ReadInt32()
	slot := reader.ReadInt16()
	itemID := reader.ReadInt32()

	item, err := plr.getItem(constant.InventoryUse, slot)
	if err != nil {
		log.Printf("petfood-handler missing item player=%s slot=%d itemID=%d err=%v packet=% X", plr.Name, slot, itemID, err, reader.GetBuffer())
		plr.noChange()
		return
	}
	if item.ID != itemID {
		log.Printf("petfood-handler item mismatch player=%s slot=%d invItemID=%d reqItemID=%d packet=% X", plr.Name, slot, item.ID, itemID, reader.GetBuffer())
		plr.noChange()
		return
	}

	meta, err := nx.GetItem(item.ID)
	if err != nil {
		log.Printf("petfood-handler nx missing player=%s slot=%d itemID=%d err=%v", plr.Name, slot, itemID, err)
		plr.noChange()
		return
	}
	if err := handlePetFoodUse(plr, slot, item, meta); err != nil {
		log.Printf("petfood-handler rejected player=%s slot=%d itemID=%d err=%v", plr.Name, slot, itemID, err)
		plr.noChange()
	}
}

func (server Server) playerPassiveRegen(conn mnet.Client, reader mpacket.Reader) {
	flag := reader.ReadInt32()

	var hp, mp int16

	if flag&0x0400 != 0 {
		hp = reader.ReadInt16()
	} else {
		hp = 0
	}

	if flag&0x1000 != 0 {
		mp = reader.ReadInt16()
	} else {
		mp = 0
	}

	player, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	if player.hp == 0 {
		return
	}

	hpCap := int16(400)
	mpCap := int16(1000)
	if player.chairID != 0 {
		if chair, err := nx.GetItem(player.chairID); err == nil {
			if chair.RecoveryHP > 0 {
				hpCap = int16(chair.RecoveryHP)
			}
			if chair.RecoveryMP > 0 {
				mpCap = int16(chair.RecoveryMP)
			}
		}
	}

	if hp < 0 || mp < 0 || hp > hpCap || mp > mpCap {
		return
	}

	if hp > 0 {
		player.giveHP(hp)
	}
	if mp > 0 {
		player.giveMP(mp)
	}

	player.Send(packetPlayerNoChange())
}

func (server Server) playerUseChair(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		log.Println(err)
		return
	}

	chairID := reader.ReadInt32()
	plr.chairID = chairID

	plr.inst.sendExcept(packetPlayerShowChair(plr.ID, chairID), plr.Conn)
	plr.Send(packetPlayerChairUpdate())
}

func (server Server) playerStand(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		log.Println(err)
		return
	}

	chairIndex := reader.ReadInt16()

	plr.chairID = 0
	plr.inst.sendExcept(packetPlayerShowChair(plr.ID, 0), plr.Conn)
	plr.Send(packetPlayerChairResult(chairIndex))
	plr.Send(packetPlayerChairUpdate())
}

func (server Server) playerChairHeal(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		log.Println(err)
		return
	}

	healAmount := reader.ReadInt16()

	if plr.chairID == 0 {
		return
	}

	chair, err := nx.GetItem(plr.chairID)
	if err != nil {
		return
	}

	if healAmount > int16(chair.RecoveryHP) {
		return
	}

	if time.Since(plr.lastChairHeal) < 10*time.Second {
		return
	}

	plr.giveHP(healAmount)
	plr.lastChairHeal = time.Now()
}

func (server Server) playerClientTick3A(conn mnet.Client, reader mpacket.Reader) {
	// The v48 client emits opcode 0x3A with no payload from the timed regen/sit loop.
}

func (server Server) playerAddSkillPoint(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		return
	}

	tick := reader.ReadInt32() // leading tick/unknown int

	skillID := reader.ReadInt32()
	_ = tick
	baseSkillID := skillID / 10000
	if baseSkillID == 0 {
		if plr.remainingBeginnerSP() < 1 {
			return
		}
	} else if plr.sp < 1 {
		return // hacker
	}

	skill, ok := plr.skills[skillID]

	if ok {
		skill, err = createPlayerSkillFromData(skillID, skill.Level+1)

		if err != nil {
			log.Printf("playerAddSkillPoint updateSkill failed: player=%s skillID=%d nextLevel=%d err=%v", plr.Name, skillID, skill.Level+1, err)
			return
		}

		plr.updateSkill(skill)
	} else {
		// check if class can have skill
		if !validateSkillWithJob(plr.job, baseSkillID) {
			log.Printf("playerAddSkillPoint invalid for job: player=%s job=%d skillID=%d baseSkillID=%d", plr.Name, plr.job, skillID, baseSkillID)
			conn.Send(packetPlayerNoChange())
			return
		}

		skill, err = createPlayerSkillFromData(skillID, 1)

		if err != nil {
			log.Printf("playerAddSkillPoint createSkill failed: player=%s skillID=%d err=%v", plr.Name, skillID, err)
			return
		}

		plr.updateSkill(skill)
	}

	if baseSkillID != 0 {
		plr.giveSP(-1)
	}
}

func validateSkillWithJob(jobID int16, baseSkillID int32) bool {
	if baseSkillID == 0 { // Beginner skills
		return true
	}

	switch jobID {
	case constant.WarriorJobID:
		if baseSkillID != constant.WarriorJobID {
			return false
		}
	case constant.FighterJobID:
		if baseSkillID != constant.WarriorJobID && baseSkillID != constant.FighterJobID {
			return false
		}
	case constant.CrusaderJobID:
		if baseSkillID != constant.WarriorJobID && baseSkillID != constant.FighterJobID && baseSkillID != constant.CrusaderJobID {
			return false
		}
	case constant.PageJobID:
		if baseSkillID != constant.WarriorJobID && baseSkillID != constant.PageJobID {
			return false
		}
	case constant.WhiteKnightJobID:
		if baseSkillID != constant.WarriorJobID && baseSkillID != constant.PageJobID && baseSkillID != constant.WhiteKnightJobID {
			return false
		}
	case constant.SpearmanJobID:
		if baseSkillID != constant.WarriorJobID && baseSkillID != constant.SpearmanJobID {
			return false
		}
	case constant.DragonKnightJobID:
		if baseSkillID != constant.WarriorJobID && baseSkillID != constant.SpearmanJobID && baseSkillID != constant.DragonKnightJobID {
			return false
		}
	case constant.MagicianJobID:
		if baseSkillID != constant.MagicianJobID {
			return false
		}
	case constant.FirePoisonWizardJobID:
		if baseSkillID != constant.MagicianJobID && baseSkillID != constant.FirePoisonWizardJobID {
			return false
		}
	case constant.FirePoisonMageJobID:
		if baseSkillID != constant.MagicianJobID && baseSkillID != constant.FirePoisonWizardJobID && baseSkillID != constant.FirePoisonMageJobID {
			return false
		}
	case constant.IceLightWizardJobID:
		if baseSkillID != constant.MagicianJobID && baseSkillID != constant.IceLightWizardJobID {
			return false
		}
	case constant.IceLightMageJobID:
		if baseSkillID != constant.MagicianJobID && baseSkillID != constant.IceLightWizardJobID && baseSkillID != constant.IceLightMageJobID {
			return false
		}
	case constant.ClericJobID:
		if baseSkillID != constant.MagicianJobID && baseSkillID != constant.ClericJobID {
			return false
		}
	case constant.PriestJobID:
		if baseSkillID != constant.MagicianJobID && baseSkillID != constant.ClericJobID && baseSkillID != constant.PriestJobID {
			return false
		}
	case constant.BowmanJobID:
		if baseSkillID != constant.BowmanJobID {
			return false
		}
	case constant.HunterJobID:
		if baseSkillID != constant.BowmanJobID && baseSkillID != constant.HunterJobID {
			return false
		}
	case constant.RangerJobID:
		if baseSkillID != constant.BowmanJobID && baseSkillID != constant.HunterJobID && baseSkillID != constant.RangerJobID {
			return false
		}
	case constant.CrossbowmanJobID:
		if baseSkillID != constant.BowmanJobID && baseSkillID != constant.CrossbowmanJobID {
			return false
		}
	case constant.SniperJobID:
		if baseSkillID != constant.BowmanJobID && baseSkillID != constant.CrossbowmanJobID && baseSkillID != constant.SniperJobID {
			return false
		}
	case constant.ThiefJobID:
		if baseSkillID != constant.ThiefJobID {
			return false
		}
	case constant.AssassinJobID:
		if baseSkillID != constant.ThiefJobID && baseSkillID != constant.AssassinJobID {
			return false
		}
	case constant.HermitJobID:
		if baseSkillID != constant.ThiefJobID && baseSkillID != constant.AssassinJobID && baseSkillID != constant.HermitJobID {
			return false
		}
	case constant.BanditJobID:
		if baseSkillID != constant.ThiefJobID && baseSkillID != constant.BanditJobID {
			return false
		}
	case constant.ChiefBanditJobID:
		if baseSkillID != constant.ThiefJobID && baseSkillID != constant.BanditJobID && baseSkillID != constant.ChiefBanditJobID {
			return false
		}
	case constant.GmJobID:
		if baseSkillID != constant.GmJobID {
			return false
		}
	case constant.SuperGmJobID:
		if baseSkillID != constant.GmJobID && baseSkillID != constant.SuperGmJobID {
			return false
		}
	default:
		return false
	}

	return true
}

func (server *Server) playerEnterCashShop(conn mnet.Client, reader mpacket.Reader) {
	server.migrating[conn] = true
	player, err := server.players.GetFromConn(conn)
	if err != nil {
		log.Println("Unable to get Player from connection", conn)
		return
	}

	// Expire Summon Buffs
	player.expireSummons()
	server.removeSummonsFromField(player)
	player.saveBuffSnapshot()

	if len(server.cashShop.IP) == 4 && server.cashShop.Port != 0 {
		server.startCashShopMigrationAsync(conn, player)
	} else {
		delete(server.migrating, conn)
		conn.Send(packetCannotEnterCashShop())
	}
}

func (server *Server) removeSummonsFromField(player *Player) {
	if player.summons != nil {
		if field, ok := server.fields[player.mapID]; ok && field != nil {
			if inst, e := field.getInstance(player.inst.id); e == nil && inst != nil {
				if player.summons.puppet != nil {
					inst.send(packetRemoveSummon(player.ID, player.summons.puppet.SkillID, constant.SummonRemoveReasonCancel))
				}
				if player.summons.summon != nil {
					inst.send(packetRemoveSummon(player.ID, player.summons.summon.SkillID, constant.SummonRemoveReasonCancel))
				}
			}
		}
		player.summons.puppet = nil
		player.summons.summon = nil
	}
}

func (server *Server) playerUsePortal(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	portalCount := reader.ReadByte()
	if plr.portalCount != portalCount {
		log.Printf("playerUsePortal portalCount mismatch: decoded={player=%s portalCount=%d expected=%d}; accepting client value", plr.Name, portalCount, plr.portalCount)
		plr.portalCount = portalCount
	}
	portalTick := reader.ReadInt32()
	portalName := reader.ReadString(reader.ReadInt16())
	unk1 := reader.ReadByte()
	unk2 := reader.ReadByte()
	_ = portalTick
	_ = unk1
	_ = unk2

	curField, ok := server.fields[plr.mapID]
	if !ok || curField == nil {
		return
	}

	instID := -1
	if plr.inst != nil {
		instID = plr.inst.id
	}

	srcInst, err := curField.getInstance(instID)
	if err != nil {
		if inst0, e2 := curField.getInstance(0); e2 == nil {
			if _, has := inst0.getPlayerFromID(plr.ID); has != nil {
				return
			}
			plr.inst = inst0
			srcInst = inst0
		} else {
			return
		}
	}

	chooseDstPortal := func(dstInst *fieldInstance, backToMapID int32, srcName, preferName string) (portal, error) {
		if preferName != "" {
			if p, e := dstInst.getPortalFromName(preferName); e == nil {
				return p, nil
			}
		}
		for _, p := range dstInst.portals {
			if p.destFieldID == backToMapID && p.destName == srcName {
				return p, nil
			}
		}
		for _, p := range dstInst.portals {
			if p.destFieldID == backToMapID {
				return p, nil
			}
		}
		return dstInst.getRandomSpawnPortal()
	}

	if portalName == "" {
		// Death revive to return map
		if plr.hp == 0 {
			dstFld, ok := server.fields[curField.Data.ReturnMap]
			if !ok || dstFld == nil {
				return
			}

			var dstInst *fieldInstance
			if plr.event != nil {
				dstInst, err = ensureFieldInstance(dstFld, plr.event.instanceID, &server.rates, server)
			} else {
				dstInst, err = dstFld.getInstance(instID)
				if err != nil {
					dstInst, err = dstFld.getInstance(0)
				}
			}
			if err != nil {
				return
			}

			dstPortal, err := chooseDstPortal(dstInst, curField.id, "", "")
			if err != nil {
				conn.Send(packetPlayerNoChange())
				return
			}

			if err := server.warpPlayer(plr, dstFld, dstPortal, true); err != nil {
				return
			}

			plr.setHP(50)
			return
		}
	}

	if portalName == "" {
		log.Printf("playerUsePortal empty portal name: player=%s hp=%d map=%d", plr.Name, plr.hp, plr.mapID)
		conn.Send(packetPlayerNoChange())
		return
	}

	srcPortal, err := srcInst.getPortalFromName(portalName)
	if err != nil {
		log.Printf("playerUsePortal source portal not found: player=%s portal=%q map=%d", plr.Name, portalName, plr.mapID)
		conn.Send(packetPlayerNoChange())
		return
	}

	if !plr.checkPos(srcPortal.pos, 100, 100) {
		if conn.GetAdminLevel() > 0 {
			conn.Send(packetMessageRedText("Portal - " + srcPortal.pos.String() + " Player - " + plr.pos.String()))
		}
		conn.Send(packetPlayerNoChange())
		return
	}

	dstFld, ok := server.fields[srcPortal.destFieldID]
	if !ok || dstFld == nil {
		conn.Send(packetPlayerNoChange())
		return
	}

	var dstInst *fieldInstance
	if plr.event != nil {
		dstInst, err = ensureFieldInstance(dstFld, plr.event.instanceID, &server.rates, server)
	} else {
		dstInst, err = dstFld.getInstance(instID)
		if err != nil {
			dstInst, err = dstFld.getInstance(0)
		}
	}
	if err != nil {
		conn.Send(packetPlayerNoChange())
		return
	}

	dstPortal, err := chooseDstPortal(dstInst, curField.id, srcPortal.name, srcPortal.destName)
	if err != nil {
		conn.Send(packetPlayerNoChange())
		return
	}

	if plr.event != nil {
		ok = plr.event.beforePortalCallback(scriptPlayerWrapper{plr: plr, server: server},
			scriptMapWrapper{inst: srcInst, server: server},
			scriptMapWrapper{inst: dstInst, server: server})

		if !ok {
			plr.Send(packetPlayerNoChange())
			return
		}
	}

	if !dstInst.getPortalEnabled(dstPortal.name) {
		plr.Send(packetPlayerNoChange())
		return
	}

	if err := server.warpPlayer(plr, dstFld, dstPortal, true); err != nil {
		return
	}

	if plr.event != nil {
		plr.event.afterPortalCallback(scriptPlayerWrapper{plr: plr, server: server}, scriptMapWrapper{inst: dstInst, server: server})
	}
}

func (server Server) playerUseScriptedPortal(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		return
	}

	tryPortalName := func(r mpacket.Reader, withCount, withTick bool, lenSize int) string {
		if withCount {
			portalCount := r.ReadByte()
			if plr.portalCount != portalCount {
				plr.portalCount = portalCount
			}
		}

		if withTick {
			_ = r.ReadInt32()
		}

		var nameLen int16
		if lenSize == 1 {
			nameLen = int16(r.ReadByte())
		} else {
			nameLen = r.ReadInt16()
		}

		if nameLen <= 0 {
			return ""
		}

		name := r.ReadString(nameLen)
		if name == "" {
			return ""
		}

		if _, err := plr.inst.getPortalFromName(name); err == nil {
			return name
		}

		return ""
	}

	portalName := ""
	for _, c := range []struct {
		withCount bool
		withTick  bool
		lenSize   int
	}{
		{true, true, 2},
		{false, true, 2},
		{true, false, 2},
		{false, false, 2},
		{true, true, 1},
		{false, true, 1},
		{true, false, 1},
		{false, false, 1},
	} {
		if name := tryPortalName(reader, c.withCount, c.withTick, c.lenSize); name != "" {
			portalName = name
			break
		}
	}

	if portalName == "" {
		plr.Send(packetPlayerNoChange())
		return
	}

	srcPortal, err := plr.inst.getPortalFromName(portalName)

	if err != nil {
		plr.Send(packetPlayerNoChange())
		return
	}

	// Validate range to prevent teleport hacks
	if !plr.checkPos(srcPortal.pos, 100, 100) {
		if conn.GetAdminLevel() > 0 {
			plr.Send(packetMessageRedText("ScriptedPortal - " + srcPortal.pos.String() + " Player - " + plr.pos.String()))
		}
		plr.Send(packetPlayerNoChange())
		return
	}

	if srcPortal.script != "" {
		if program, ok := server.portalScriptStore.scripts[srcPortal.script]; ok {
			warped, blocked, err := runPortalScript(program, plr, &server, srcPortal)
			if err != nil {
				log.Println("portal script error:", srcPortal.script, err)
				plr.Send(packetPlayerNoChange())
				return
			}
			if warped {
				return
			}
			if blocked {
				plr.Send(packetPlayerNoChange())
				return
			}
		}
	}

	warp := func(plr *Player, mapID int32, portalName string) {
		dstField, ok := server.fields[mapID]

		if !ok {
			plr.Send(packetPlayerNoChange())
			return
		}

		inst, err := dstField.getInstance(plr.inst.id)

		if err != nil {
			log.Println(err)
			plr.Send(packetPlayerNoChange())
			return
		}

		portal, err := inst.getPortalFromName(portalName)

		if err != nil {
			log.Println(err)
			plr.Send(packetPlayerNoChange())
			return
		}

		server.warpPlayer(plr, dstField, portal, true)

		if mapID == constant.MapBossZakumWaiting {
			remaining := server.getZakumExpeditionRemainingSeconds(plr.inst.id)
			if remaining > 0 {
				plr.Send(packetShowCountdown(remaining))
			} else {
				plr.Send(packetHideCountdown())
			}
		}
	}

	checkMap := func(plr *Player, mapID int32, checkActive bool, maxPlayers int, minLevel byte) bool {
		dstField, ok := server.fields[mapID]

		if !ok {
			plr.Send(packetPlayerNoChange())
			return true
		}

		inst, err := dstField.getInstance(plr.inst.id)

		if err != nil {
			log.Println(err)
			plr.Send(packetPlayerNoChange())
			return true
		}

		if checkActive {
			bossActive, ok := inst.properties["eventActive"].(bool)
			if !ok {
				bossActive = false
			}

			if bossActive {
				plr.Send(packetMessageRedText("The fight is already active. Please try again later."))
				plr.Send(packetPlayerNoChange())
				return bossActive
			}
		}

		if maxPlayers > 0 && len(inst.players) >= maxPlayers {
			plr.Send(packetMessageRedText("The boss room is currently full."))
			plr.Send(packetPlayerNoChange())
			return true
		}

		if plr.level < minLevel {
			plr.Send(packetMessageRedText(fmt.Sprintf("You must be level %d or higher to enter.", minLevel)))
			plr.Send(packetPlayerNoChange())
			return true
		}

		return false
	}

	switch portalName {
	case constant.PortalFreeMarketEnter:
		warp(plr, constant.MapFreeMarket, "out00")
	case constant.PortalFreeMarketLeave:
		previousMap := plr.previousMap
		warp(plr, previousMap, "market00")
		plr.previousMap = previousMap
	case constant.PortalPapulatus:
		switch plr.mapID {
		case constant.MapHeliosTower2ndFloor:
			if server.transports != nil && !server.transports.canBoardFromMap(plr.mapID) {
				plr.Send(packetMessageRedText("The elevator is not available for this route right now."))
				plr.Send(packetPlayerNoChange())
				return
			}
			warp(plr, constant.MapHeliosTowerLudiWaitingRoom, "sp")
		case constant.MapHeliosTower99thFloor:
			if server.transports != nil && !server.transports.canBoardFromMap(plr.mapID) {
				plr.Send(packetMessageRedText("The elevator is not available for this route right now."))
				plr.Send(packetPlayerNoChange())
				return
			}
			warp(plr, constant.MapHeliosTowerKFTWaitingRoom, "sp")
		case 222080000:
			if !checkMap(plr, constant.MapBossPapulatus, true, 0, 120) {
				warp(plr, constant.MapBossPapulatus, "st00")
			}
		}
	case constant.PortalPianus:
		if plr.mapID == 230040410 {
			if !checkMap(plr, constant.MapBossPianus, false, 10, 0) {
				warp(plr, constant.MapBossPianus, "out00")
			}
		}
	case constant.PortalZakum:
		if plr.mapID == 211042300 {
			if !checkMap(plr, constant.MapBossZakum, true, 20, 50) {
				warp(plr, constant.MapBossZakumWaiting, "west00")
			}
		}
	}
}

func (server Server) playerTeleportRockOperation(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	add := reader.ReadBool()
	isVIP := reader.ReadByte() == constant.TeleportRockVIPFlag

	var mapID int32
	if add {
		mapID = plr.mapID
	} else {
		mapID = reader.ReadInt32()
	}

	if add {
		var rocks *[]int32
		var maxSlots int
		if isVIP {
			rocks = &plr.vipTeleportRocks
			maxSlots = constant.TeleportRockVIPSlots
		} else {
			rocks = &plr.regTeleportRocks
			maxSlots = constant.TeleportRockRegSlots
		}

		added := false
		for i := 0; i < maxSlots && i < len(*rocks); i++ {
			if (*rocks)[i] == constant.InvalidMap {
				(*rocks)[i] = mapID
				added = true
				break
			}
		}

		if added {
			plr.MarkDirty(DirtyTeleportRocks, time.Millisecond*300)
			if isVIP {
				plr.Send(packetTeleportRockUpdate(constant.TeleportRockModeAdd, plr.vipTeleportRocks, true))
			} else {
				plr.Send(packetTeleportRockUpdate(constant.TeleportRockModeAdd, plr.regTeleportRocks, false))
			}
		}
	} else {
		var rocks *[]int32
		if isVIP {
			rocks = &plr.vipTeleportRocks
		} else {
			rocks = &plr.regTeleportRocks
		}

		for i := 0; i < len(*rocks); i++ {
			if (*rocks)[i] == mapID {
				(*rocks)[i] = constant.InvalidMap
				plr.MarkDirty(DirtyTeleportRocks, time.Millisecond*300)
				if isVIP {
					plr.Send(packetTeleportRockUpdate(constant.TeleportRockModeDel, plr.vipTeleportRocks, true))
				} else {
					plr.Send(packetTeleportRockUpdate(constant.TeleportRockModeDel, plr.regTeleportRocks, false))
				}
				break
			}
		}
	}
}

func (server Server) warpPlayerToInstance(plr *Player, dstField *field, dstPortal portal, dstInstanceID int, usedPortal bool) error {
	return server.warpPlayerToInstanceAtPosition(plr, dstField, dstPortal, dstInstanceID, pos{}, false, usedPortal)
}

func (server Server) warpPlayerToInstanceAtPosition(plr *Player, dstField *field, dstPortal portal, dstInstanceID int, dstPos pos, useExactPosition bool, usedPortal bool) error {
	hadStarterVisualOverride := isStarterEquipOverrideMap(plr.mapID)

	srcField, ok := server.fields[plr.mapID]
	if !ok {
		return fmt.Errorf("Error in map ID %d", plr.mapID)
	}

	srcInst, err := srcField.getInstance(plr.inst.id)
	if err != nil {
		return err
	}

	var dstInst *fieldInstance
	if dstInstanceID >= 0 {
		dstInst, err = ensureFieldInstance(dstField, dstInstanceID, &server.rates, &server)
		if err != nil {
			return err
		}
	} else if plr.event != nil {
		dstInst, err = ensureFieldInstance(dstField, plr.event.instanceID, &server.rates, &server)
		if err != nil {
			return err
		}
	} else {
		dstInst, err = dstField.getInstance(plr.inst.id)
		if err != nil {
			if dstInst, err = dstField.getInstance(0); err != nil {
				return err
			}
		}
	}

	var keptSummon *summon
	if plr.summons != nil && plr.summons.summon != nil {
		keptSummon = plr.summons.summon
	}

	server.removeSummonsFromField(plr)

	if err = srcInst.removePlayer(plr, usedPortal); err != nil {
		return err
	}

	plr.setMapID(dstField.id)
	plr.mapPos = dstPortal.id
	if useExactPosition {
		snapped := dstInst.fhHist.getFinalPosition(newPos(dstPos.x, dstPos.y, dstPos.foothold))
		plr.pos = snapped
		if portalID, portalErr := dstInst.calculateNearestSpawnPortalID(snapped); portalErr == nil {
			plr.mapPos = portalID
		}
	} else {
		plr.pos = dstInst.fhHist.getFinalPosition(newPos(dstPortal.pos.x, dstPortal.pos.y, 0))
	}
	plr.portalCount++

	plr.Send(packetMapChange(dstField.id, int32(server.id), dstPortal.id, plr.hp))

	if err = dstInst.addPlayer(plr); err != nil {
		return err
	}
	plr.refreshQuestCompletionNotifications(false)

	if hadStarterVisualOverride != isStarterEquipOverrideMap(plr.mapID) {
		plr.refreshStarterVisualEquipSlots()
		plr.Send(packetInventoryChangeEquip(*plr))
		dstInst.broadcastAvatarChange(plr)
	}

	if plr.event != nil && plr.event.onMapChangeCallback != nil {
		plr.event.onMapChangeCallback(
			scriptPlayerWrapper{plr: plr, server: &server},
			scriptMapWrapper{inst: dstInst, server: &server},
		)
	}

	if keptSummon != nil && plr.shouldKeepSummonOnTransfer(keptSummon) {
		snapped := dstInst.fhHist.getFinalPosition(newPos(plr.pos.x, plr.pos.y, 0))
		keptSummon.Pos = snapped
		keptSummon.Foothold = snapped.foothold
		keptSummon.Stance = 0
		plr.addSummon(keptSummon)
	} else {
		// Buff is gone or summon missing, do not keep it.
		if plr.summons != nil {
			if plr.summons.summon == keptSummon {
				plr.summons.summon = nil
			}
			if plr.summons.puppet == keptSummon {
				plr.summons.puppet = nil
			}
		}
	}

	if plr.petCashID != 0 && plr.pet.spawned {
		plr.pet.pos = plr.pos
		plr.pet.pos.y -= 15
		dstInst.send(packetPetSpawn(plr.ID, plr.pet, plr.petAccessoryItemID()))
	}

	server.handleWeddingMapLeave(plr, dstField.id)

	if plr.partnerID > 0 {
		if partner, err := server.players.GetFromID(plr.partnerID); err == nil {
			partner.Send(packetNotifyWeddingPartnerTransfer(plr.ID, plr.mapID))
			plr.Send(packetNotifyWeddingPartnerTransfer(partner.ID, partner.mapID))
		}
	}

	return nil
}

func (server Server) warpPlayer(plr *Player, dstField *field, dstPortal portal, usedPortal bool) error {
	return server.warpPlayerToInstance(plr, dstField, dstPortal, -1, usedPortal)
}

func (server Server) playerMoveInventoryItem(conn mnet.Client, reader mpacket.Reader) {
	_ = reader.ReadInt32() // leading tick/unknown int
	inv := reader.ReadByte()
	pos1 := reader.ReadInt16()
	pos2 := reader.ReadInt16()
	amount := reader.ReadInt16()

	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		return
	}

	var maxInvSize byte

	switch inv {
	case constant.InventoryEquip:
		maxInvSize = plr.equipSlotSize
	case constant.InventoryUse:
		maxInvSize = plr.useSlotSize
	case constant.InventorySetup:
		maxInvSize = plr.setupSlotSize
	case constant.InventoryEtc:
		maxInvSize = plr.etcSlotSize
	case constant.InventoryCash:
		maxInvSize = plr.cashSlotSize
	}

	if pos2 > int16(maxInvSize) {
		return // Moving to Item slot the user does not have
	}

	err = plr.moveItem(pos1, pos2, amount, inv)

	if err != nil {
		log.Println(err)
	}
}

func (server Server) playerDropMesos(conn mnet.Client, reader mpacket.Reader) {
	_ = reader.ReadInt32() // leading tick/unknown int
	amount := reader.ReadInt32()
	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		return
	}

	err = plr.dropMesos(amount)
	if err != nil {
		log.Printf("playerDropMesos failed: player=%s amount=%d err=%v", plr.Name, amount, err)
		return
	}

}

func (server Server) playerUseInventoryItem(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	plr.cleanupExpiredInventoryItems(time.Now(), true)

	_ = reader.ReadInt32() // leading tick/unknown int

	slot := reader.ReadInt16()
	itemid := reader.ReadInt32()

	item, err := plr.getItem(constant.InventoryUse, slot)
	if err != nil {
		if server.ac != nil {
			server.ac.LogInvalidItemViolation(plr.accountID)
		}
		plr.noChange()
		return
	}
	if item.ID != itemid {
		if server.ac != nil {
			server.ac.LogInvalidItemViolation(plr.accountID)
		}
		plr.noChange()
		return
	}

	meta, err := nx.GetItem(item.ID)
	if err != nil {
		plr.noChange()
		return
	}
	if plr.pet != nil && plr.pet.spawned && plr.pet.canConsumeFood(meta) {
		if err := handlePetFoodUse(plr, slot, item, meta); err != nil {
			log.Printf("playerUseInventoryItem pet food rejected: player=%s itemID=%d slot=%d err=%v", plr.Name, itemid, slot, err)
			plr.noChange()
		}
		return
	}

	nxData, err := item.validateConsumeUse(plr)
	if err != nil {
		log.Printf("playerUseInventoryItem rejected: player=%s itemID=%d slot=%d err=%v", plr.Name, itemid, slot, err)
		plr.noChange()
		return
	}

	if _, err := plr.takeItem(itemid, slot, 1, constant.InventoryUse); err != nil {
		if server.ac != nil {
			server.ac.LogInvalidItemViolation(plr.accountID)
		}
		plr.noChange()
		return
	}

	item.applyConsumeUse(plr, nxData)

}

func (server *Server) playerUseReturnScroll(conn mnet.Client, reader mpacket.Reader) {
	_ = reader.ReadInt32()       // leading tick/unknown int
	slot := reader.ReadInt16()   // inventory slot in 'use' tab
	itemID := reader.ReadInt32() // Item ID

	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	plr.cleanupExpiredInventoryItems(time.Now(), true)

	// Validate: ensure the Item at the given slot in 'use' inventory matches itemID
	found := false
	for _, it := range plr.use {
		if it.slotID == slot && it.ID == itemID && it.amount > 0 {
			found = true
			break
		}
	}
	if !found {
		// Desync or invalid request
		plr.Send(packetPlayerNoChange())
		return
	}

	meta, err := nx.GetItem(itemID)
	if err != nil {
		// Missing NX data
		plr.Send(packetPlayerNoChange())
		return
	}

	// Resolve destination field ID with sensible fallbacks
	var dstFieldID int32
	// Prefer MoveTo from Item data if available
	if meta.MoveTo != 0 {
		dstFieldID = meta.MoveTo
	}

	// If MoveTo is not present, try Player's previous map
	if dstFieldID == 0 && plr.previousMap != 0 {
		dstFieldID = plr.previousMap
	}

	// If still unknown, try the current map's ReturnMap
	if dstFieldID == 0 {
		if curField, ok := server.fields[plr.mapID]; ok && curField.Data.ReturnMap != 0 {
			dstFieldID = curField.Data.ReturnMap
		}
	}

	// Final fallback: if nothing resolved, don't change state
	if dstFieldID == 0 {
		plr.Send(packetPlayerNoChange())
		return
	}

	// Resolve destination field
	dstField, ok := server.fields[dstFieldID]
	if !ok {
		if dstField == nil {
			if curField, ok2 := server.fields[plr.mapID]; ok2 && curField.Data.ReturnMap != 0 {
				if f2, ok3 := server.fields[curField.Data.ReturnMap]; ok3 {
					dstField = f2
				}
			}
		}
		// If still unresolved, abort
		if dstField == nil {
			plr.Send(packetPlayerNoChange())
			return
		}
	}

	// Resolve destination instance (use same index if possible, else 0)
	dstInst, err := dstField.getInstance(plr.inst.id)
	if err != nil {
		dstInst, err = dstField.getInstance(0)
		if err != nil {
			plr.Send(packetPlayerNoChange())
			return
		}
	}

	// Pick a spawn portal
	portal, err := dstInst.getRandomSpawnPortal()
	if err != nil {
		plr.Send(packetPlayerNoChange())
		return
	}

	// Consume one scroll from the specified slot in 'use' inventory (invID 2)
	if _, err := plr.takeItem(itemID, slot, 1, 2); err != nil {
		// If we fail to consume, do not warp
		plr.Send(packetPlayerNoChange())
		return
	}

	_ = server.warpPlayer(plr, dstField, portal, true)
}

func (server *Server) playerUseScroll(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	plr.cleanupExpiredInventoryItems(time.Now(), true)

	tick := reader.ReadInt32() // leading tick/unknown int

	scrollSlot := reader.ReadInt16() // USE inv slot (scroll)
	targetSlot := reader.ReadInt16() // equip slot (negative if equipped)
	flags := reader.ReadInt16()
	whiteScroll := flags&0x02 != 0
	_ = tick

	if targetSlot < -100 {
		plr.Send(packetPlayerNoChange())
		return
	}

	// Load items
	scroll := plr.findUseItemBySlot(scrollSlot)
	equip := plr.findEquipBySlot(targetSlot)
	if scroll == nil || equip == nil || scroll.amount < 1 || equip.amount != 1 {
		plr.Send(packetPlayerNoChange())
		return
	}

	// Data and basic checks
	scrollMeta, err := nx.GetItem(scroll.ID)
	if err != nil {
		plr.Send(packetPlayerNoChange())
		return
	}
	// Type compatibility and basic checks
	if !validateScrollTarget(scroll.ID, equip.ID) {
		plr.Send(packetPlayerNoChange())
		return
	}
	if int(scrollMeta.Success) == 0 || equip.getSlots() == 0 {
		plr.Send(packetPlayerNoChange())
		return
	}
	if whiteScroll {
		plr.Send(packetPlayerNoChange())
		return
	}

	// Consume scroll
	if _, err := plr.takeItem(scroll.ID, scrollSlot, 1, 2); err != nil {
		plr.Send(packetPlayerNoChange())
		return
	}

	// consume slot
	equip.setSlots(equip.getSlots() - 1)

	// Roll success/failure
	rand.Seed(time.Now().UnixNano())
	successRoll := rand.Intn(100)

	if successRoll < int(scrollMeta.Success) {
		// Success: apply stats, decrement slot, increment scroll count
		equip.applyScrollEffects(scrollMeta)
		equip.incrementScrollCount()

		// Persist and update in-memory slice
		equip.save(plr.ID)
		plr.updateItem(*equip)

		// Send full Item update so client refreshes stats/slots
		plr.Send(packetInventoryAddItem(*equip, true))
		// Optional: refresh avatar appearance (won't change looks, but safe)
		plr.Send(packetInventoryChangeEquip(*plr))
		if plr.inst != nil {
			plr.inst.broadcastAvatarChange(plr)
		}
		plr.Send(packetUseScroll(plr.ID, true, false, false))
	} else {
		curseRoll := rand.Intn(100)
		if curseRoll < int(scrollMeta.Cursed) {
			// Destroy the equip
			plr.removeItem(*equip, false)
			plr.Send(packetUseScroll(plr.ID, false, true, false))
		} else {
			equip.save(plr.ID)
			plr.updateItem(*equip)
			plr.Send(packetInventoryAddItem(*equip, true))
			plr.Send(packetUseScroll(plr.ID, false, false, false))
		}
	}
}

func (server *Server) playerUseCash(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	server.handleCashItemUse(plr, reader)

}

func (server *Server) playerEntrustedShop(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	mode := reader.ReadByte()
	if mode != 0 {
		plr.Send(packetEntrustedShopResult(merchantCheckResultFailed))
		return
	}

	cashID := reader.ReadInt64()
	item, _, err := plr.GetItemByCashID(constant.InventoryCash, cashID)
	if err != nil {
		plr.Send(packetEntrustedShopResult(merchantCheckResultFailed))
		return
	}
	if item.ID/10000 != 503 {
		plr.Send(packetEntrustedShopResult(merchantCheckResultFailed))
		return
	}
	if active, ok := server.merchantByChar[plr.ID]; ok && active != nil {
		plr.Send(packetEntrustedShopOpenElsewhere(active.mapID, plr.ChannelID))
		return
	}
	if shopID, _, _, err := merchantLoadRetrieval(plr.ID); err == nil && shopID != 0 {
		plr.Send(packetEntrustedShopResult(merchantCheckResultFredrick))
		return
	}
	if err := server.primeMerchantPermit(plr, item); err != nil {
		log.Printf("merchant check failed: char=%d map=%d err=%v", plr.ID, plr.mapID, err)
		plr.Send(packetEntrustedShopResult(merchantCheckResultFailed))
		return
	}

	plr.Send(packetEntrustedShopResult(merchantCheckResultSuccess))
}

func (server Server) playerPickupItem(conn mnet.Client, reader mpacket.Reader) {
	_ = reader.ReadByte()  // mode/unknown
	_ = reader.ReadInt32() // leading tick/unknown int
	_ = reader.ReadInt32() // position/unused in server logic

	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	dropID := reader.ReadInt32()
	pos := plr.pos

	err, drop := plr.inst.dropPool.findDropFromID(dropID)

	if err != nil {
		plr.Send(packetDropNotAvailable())
		log.Printf("drop Unavailable: %v\nError: %s", drop, err)
		return
	}

	if plr.pos.x-pos.x > 800 || plr.pos.y-pos.y > 600 {
		// Hax
		log.Printf("Player: %s tried to pickup an Item from far away", plr.Name)
		plr.Send(packetDropNotAvailable())
		plr.Send(packetInventoryDontTake())
		return
	}

	if drop.mesos > 0 {
		amount := drop.mesos
		if !drop.byPlayer {
			amount = int32(plr.inst.dropPool.rates.mesos * float32(drop.mesos))
		}
		plr.giveMesos(amount)
	} else {
		_, err = plr.GiveItem(drop.item)
		if err != nil {
			plr.Send(packetInventoryFull())
			plr.Send(packetInventoryDontTake())
			return
		}

	}

	plr.inst.dropPool.playerAttemptPickup(drop, plr, 2)

}

func (server Server) playerTakeDamage(conn mnet.Client, reader mpacket.Reader) {
	// 21 FF  or -1 is mob
	// 21 FE  or -2 is bump
	// Anything bigger than -1 is magic

	_ = reader.ReadInt32() // leading tick/unknown int
	dmgType := int8(reader.ReadByte())

	if dmgType == -2 {
		server.playerBumpDamage(conn, reader)
	} else {
		server.mobDamagePlayer(conn, reader, dmgType)
	}
}

func (server Server) playerBumpDamage(conn mnet.Client, reader mpacket.Reader) {
	damage := reader.ReadInt32() // Damage amount

	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	// The client reports Poison Mist contact as bump damage; ignore that and let
	// the server-owned mist tick handle mob poisoning instead.
	if plr.inst != nil && plr.inst.mistPool.playerInPoisonMist(plr.pos) {
		return
	}

	plr.damagePlayer(int16(damage))

}

func (server Server) getPlayerInstance(conn mnet.Client, reader mpacket.Reader) (*fieldInstance, error) {
	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		return nil, err
	}
	if plr == nil || plr.inst == nil {
		return nil, fmt.Errorf("player has no active instance")
	}

	field, ok := server.fields[plr.mapID]

	if !ok {
		return nil, fmt.Errorf("field %d not found", plr.mapID)
	}

	inst, err := field.getInstance(plr.inst.id)

	if err != nil {
		return nil, err
	}

	return inst, nil
}

func buddyCount(characterID int32) (int32, error) {
	var count int32
	err := common.DB.QueryRow("SELECT COUNT(*) FROM buddy WHERE characterID=?", characterID).Scan(&count)
	return count, err
}

func loadBuddyCharacterByID(id int32) (string, int32, bool, byte, error) {
	var name string
	var channelID int32
	var cashShop bool
	var worldID byte
	err := common.DB.QueryRow("SELECT Name,channelID,inCashShop,worldID FROM characters WHERE ID=?", id).Scan(&name, &channelID, &cashShop, &worldID)
	return name, channelID, cashShop, worldID, err
}

func (server *Server) acceptBuddyRequest(plr *Player, friendID int32) error {
	friendName, friendChannel, cashShop, _, err := loadBuddyCharacterByID(friendID)
	if err != nil {
		return err
	}

	var friendBuddySize int32
	if err := common.DB.QueryRow("SELECT buddyListSize FROM characters WHERE ID=?", friendID).Scan(&friendBuddySize); err != nil {
		return err
	}

	friendBuddyCount, err := buddyCount(friendID)
	if err != nil {
		return err
	}

	if friendBuddyCount >= friendBuddySize {
		plr.Send(packetBuddyOtherFullList())
		return nil
	}

	tx, err := common.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	res, err := tx.Exec("UPDATE buddy SET accepted=1 WHERE characterID=? AND friendID=? AND accepted=0", plr.ID, friendID)
	if err != nil {
		return err
	}

	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return nil
	}

	res, err = tx.Exec("UPDATE buddy SET accepted=1 WHERE characterID=? AND friendID=?", friendID, plr.ID)
	if err != nil {
		return err
	}

	rowsAffected, err = res.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		if _, err := tx.Exec("INSERT INTO buddy(characterID,friendID,accepted) VALUES(?,?,1)", friendID, plr.ID); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}

	if friendChannel == -1 {
		plr.addOfflineBuddy(friendID, friendName)
	} else {
		plr.addOnlineBuddy(friendID, friendName, friendChannel, cashShop)
	}
	plr.Send(packetBuddySetDone(plr.buddyList))

	if recipient, err := server.players.GetFromID(friendID); err != nil {
		server.world.Send(internal.PacketChannelBuddyEvent(2, friendID, plr.ID, plr.Name, server.id))
	} else {
		recipient.addOnlineBuddy(plr.ID, plr.Name, int32(server.id), false)
		recipient.Send(packetBuddySetDone(recipient.buddyList))
	}

	return nil
}

func (server *Server) playerBuddyOperation(conn mnet.Client, reader mpacket.Reader) {
	op := reader.ReadByte()

	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	switch op {
	case 1: // Add
		if plr.buddyListFull() {
			conn.Send(packetBuddyPlayerFullList())
			return
		}

		name := reader.ReadString(reader.ReadInt16())
		if len(name) < 4 || len(name) > 12 {
			return
		}

		var charID int32
		var accountID int32
		var buddyListSize int32
		err = common.DB.QueryRow(
			"SELECT ID,accountID,buddyListSize FROM characters WHERE BINARY Name=? AND worldID=?",
			name,
			conn.GetWorldID(),
		).Scan(&charID, &accountID, &buddyListSize)
		if err != nil {
			if err == sql.ErrNoRows {
				conn.Send(packetBuddyNameNotRegistered())
				return
			}
			log.Println(err)
			return
		}

		if accountID == conn.GetAccountID() {
			return
		}

		if idx := plr.buddyIndex(charID); idx >= 0 {
			if plr.buddyList[idx].status == buddyStatusPending {
				if err := server.acceptBuddyRequest(plr, charID); err != nil {
					log.Println(err)
				}
				return
			}

			conn.Send(packetBuddyAlreadyAdded())
			return
		}

		var pendingAccepted bool
		err = common.DB.QueryRow("SELECT accepted FROM buddy WHERE characterID=? AND friendID=?", charID, plr.ID).Scan(&pendingAccepted)
		if err == nil {
			if !pendingAccepted {
				conn.Send(packetBuddyAlreadyAdded())
				return
			}
			conn.Send(packetBuddyAlreadyAdded())
			return
		}
		if err != nil && err != sql.ErrNoRows {
			log.Println(err)
			return
		}

		recipientBuddyCount, err := buddyCount(charID)
		if err != nil {
			log.Println(err)
			return
		}
		if recipientBuddyCount >= buddyListSize {
			conn.Send(packetBuddyOtherFullList())
			return
		}

		if conn.GetAdminLevel() == 0 {
			var adminLevel int
			err = common.DB.QueryRow("SELECT adminLevel FROM accounts WHERE accountID=?", accountID).Scan(&adminLevel)
			if err != nil {
				log.Println(err)
				return
			}
			if adminLevel > 0 {
				conn.Send(packetBuddyIsGM())
				return
			}
		}

		if _, err = common.DB.Exec("INSERT INTO buddy(characterID,friendID,accepted) VALUES(?,?,0)", charID, plr.ID); err != nil {
			log.Println(err)
			return
		}

		if recipient, err := server.players.GetFromID(charID); err != nil {
			server.world.Send(internal.PacketChannelBuddyEvent(1, charID, plr.ID, plr.Name, server.id))
		} else {
			recipient.addPendingBuddy(plr.ID, plr.Name, int32(server.id), false)
			recipient.Send(packetBuddyReceiveRequest(plr.ID, plr.Name, int32(server.id)))
		}
	case 2: // Accept request
		friendID := reader.ReadInt32()
		if err := server.acceptBuddyRequest(plr, friendID); err != nil {
			log.Println(err)
		}
	case 3: // Delete/reject friend
		id := reader.ReadInt32()
		if _, err = common.DB.Exec("DELETE FROM buddy WHERE (characterID=? AND friendID=?) OR (characterID=? AND friendID=?)", id, plr.ID, plr.ID, id); err != nil {
			log.Println(err)
			return
		}

		plr.removeBuddy(id)
		plr.Send(packetBuddyDeleteDone(plr.buddyList))

		if recipient, err := server.players.GetFromID(id); err != nil {
			server.world.Send(internal.PacketChannelBuddyEvent(3, id, plr.ID, "", server.id))
		} else if recipient.hasBuddy(plr.ID) {
			recipient.removeBuddy(plr.ID)
			recipient.Send(packetBuddyDeleteDone(recipient.buddyList))
		}
	default:
		log.Println("Unknown buddy operation:", op)
	}
}

func (server *Server) playerPartyInfo(conn mnet.Client, reader mpacket.Reader) {
	op := reader.ReadByte()

	switch op {
	case 1: // create party
		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.party != nil {
			plr.Send(packetPartyAlreadyJoined())
			return
		}

		server.world.Send(internal.PacketChannelPartyCreateRequest(plr.ID, server.id, plr.mapID, int32(plr.job), int32(plr.level), plr.Name))
	case 2: // leave party
		if b := reader.ReadByte(); b != 0 { // Not sure what this byte/bool does
			log.Println("Leave party byte is not zero:", b)
		}

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.party == nil {
			return
		}

		partyID := plr.party.ID

		// Events can only occur on the same channel therefore we can handle here
		if event, ok := server.events[partyID]; ok {
			event.playerLeaveEventCallback(scriptPlayerWrapper{plr: plr, server: server})
		}

		server.world.Send(internal.PacketChannelPartyLeave(partyID, plr.ID, false))
	case 3: // accept
		partyID := reader.ReadInt32()

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		server.world.Send(internal.PacketChannelPartyAccept(partyID, plr.ID, int32(server.id), plr.mapID, int32(plr.job), int32(plr.level), plr.Name))
	case 4: // invite
		var recipient *Player
		var err error
		if len(reader.GetRestAsBytes()) == 4 {
			id := reader.ReadInt32()
			recipient, err = server.players.GetFromID(id)
		} else {
			name := reader.ReadString(reader.ReadInt16())
			recipient, err = server.players.GetFromName(name)
		}

		if err != nil {
			conn.Send(packetPartyUnableToFindPlayer())
			return
		}

		if recipient.party != nil {
			conn.Send(packetPartyAlreadyJoined())
			return
		}

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.party == nil {
			plr.Send(packetPartyUnableToFindPlayer())
			return
		}

		if plr.party.full() {
			plr.Send(packetPartyToJoinIsFull())
			return
		}

		recipient.Send(packetPartyInviteNotice(plr.party.ID, plr.Name))
	case 5: // expel
		playerID := reader.ReadInt32()

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.party == nil {
			plr.Send(packetPartyUnableToFindPlayer())
			return
		}

		server.world.Send(internal.PacketChannelPartyLeave(plr.party.ID, playerID, true))
	case 6: // change leader
		playerID := reader.ReadInt32()

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.party == nil || plr.party.PlayerID[0] != plr.ID || playerID == plr.ID {
			return
		}

		found := false
		for _, pid := range plr.party.PlayerID {
			if pid == playerID {
				found = true
				break
			}
		}

		if !found {
			return
		}

		server.world.Send(internal.PacketChannelPartyLeaderChange(plr.party.ID, playerID))
	default:
		log.Println("Unknown party info type:", op, reader)
	}
}

func (server Server) chatGroup(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		return
	}

	op := reader.ReadByte()

	switch op {
	case 0: // buddy
		buffer := reader.GetRestAsBytes()
		server.world.Send(internal.PacketChannelPlayerChat(internal.OpChatBuddy, plr.Name, buffer))
	case 1: // party
		buffer := reader.GetRestAsBytes()
		server.world.Send(internal.PacketChannelPlayerChat(internal.OpChatParty, plr.Name, buffer))
	case 2: // guild
		buffer := reader.GetRestAsBytes()
		server.world.Send(internal.PacketChannelPlayerChat(internal.OpChatGuild, plr.Name, buffer))
	default:
		log.Println("Unknown group chat type:", op, reader)
	}
}

func (server Server) chatSlashCommand(conn mnet.Client, reader mpacket.Reader) {
	op := reader.ReadByte()

	switch op {
	case 5: // find / map button in friend
		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}
		name := reader.ReadString(reader.ReadInt16())

		var accountID int32
		var channelID int8
		var mapID int32 = -1
		var inCashShop bool

		err = common.DB.QueryRow("SELECT accountID,channelID,mapID,inCashShop FROM characters WHERE BINARY Name=? AND worldID=?", name, conn.GetWorldID()).Scan(&accountID, &channelID, &mapID, &inCashShop)

		if err != nil || channelID == -1 {
			plr.Send(packetMessageFindResult(name, false, false, false, -1))
			return
		}

		var isGM bool

		err = common.DB.QueryRow("SELECT adminLevel from accounts where accountID=?", accountID).Scan(&isGM)

		if err != nil {
			log.Fatal(err)
			return
		}

		if isGM {
			plr.Send(packetMessageFindResult(name, false, inCashShop, false, mapID))
		} else {
			plr.Send(packetMessageFindResult(name, true, inCashShop, byte(channelID) == server.id, mapID))
		}
	case 6: // whispher
		decodeWhisper := func(raw []byte) (string, string, bool) {
			tryDecode := func(skipLeading bool, skipAfterName bool) (string, string, bool) {
				pkt := mpacket.Packet(append([]byte(nil), raw...))
				r := mpacket.NewReader(&pkt, reader.Time)
				if skipLeading {
					if len(r.GetRestAsBytes()) < 1 {
						return "", "", false
					}
					r.ReadByte()
				}
				if len(r.GetRestAsBytes()) < 2 {
					return "", "", false
				}
				nameLen := r.ReadInt16()
				if nameLen <= 0 || len(r.GetRestAsBytes()) < int(nameLen) {
					return "", "", false
				}
				name := r.ReadString(nameLen)
				if skipAfterName {
					if len(r.GetRestAsBytes()) < 1 {
						return "", "", false
					}
					r.ReadByte()
				}
				if len(r.GetRestAsBytes()) < 2 {
					return "", "", false
				}
				msgLen := r.ReadInt16()
				if msgLen < 0 || len(r.GetRestAsBytes()) < int(msgLen) {
					return "", "", false
				}
				msg := r.ReadString(msgLen)
				return name, msg, len(r.GetRestAsBytes()) == 0
			}

			if name, msg, ok := tryDecode(false, false); ok {
				return name, msg, true
			}
			if name, msg, ok := tryDecode(true, false); ok {
				return name, msg, true
			}
			if name, msg, ok := tryDecode(false, true); ok {
				return name, msg, true
			}
			return "", "", false
		}

		recepientName, msg, ok := decodeWhisper(reader.GetRestAsBytes())
		if !ok {
			log.Println("Unable to decode whisper request:", reader)
			return
		}

		if receiver, err := server.players.GetFromName(recepientName); err != nil {
			var online bool
			err := common.DB.QueryRow("SELECT COUNT(*) FROM characters WHERE BINARY Name=? AND worldID=? AND channelID != -1", recepientName, conn.GetWorldID()).Scan(&online)

			if err != nil || !online {
				conn.Send(packetMessageRedText("Incorrect character Name"))
				return
			}

			plr, err := server.players.GetFromConn(conn)

			if err != nil {
				return
			}

			plr.Send(packetMessageWhisper(plr.Name, msg, server.id))
			server.world.Send(internal.PacketChannelWhispherChat(recepientName, plr.Name, msg, server.id))
		} else {
			plr, err := server.players.GetFromConn(conn)

			if err != nil {
				return
			}

			plr.Send(packetMessageWhisper(plr.Name, msg, server.id))
			receiver.Send(packetMessageWhisper(plr.Name, msg, server.id))
		}
	default:
		log.Println("Unkown slash command type:", op, reader)
	}
}

func (server *Server) chatSendAll(conn mnet.Client, reader mpacket.Reader) {
	msg := reader.ReadString(reader.ReadInt16())

	if strings.Index(msg, "/") == 0 && conn.GetAdminLevel() > 0 {
		server.gmCommand(conn, msg)
	} else {
		player, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		inst, err := server.fields[player.mapID].getInstance(player.inst.id)

		if err != nil {
			return
		}

		inst.send(packetMessageAllChat(player.ID, conn.GetAdminLevel() > 0, msg))
	}
}

func (server Server) mobControl(conn mnet.Client, reader mpacket.Reader) {
	mobSpawnID := reader.ReadInt32()
	moveID := reader.ReadInt16()
	skillPossibleByte := reader.ReadByte()
	action := reader.ReadInt8()
	skill1 := reader.ReadByte()
	skill2 := reader.ReadByte()
	skill3 := reader.ReadByte()
	skill4 := reader.ReadByte()
	_ = reader.ReadByte()  // unknown
	_ = reader.ReadInt32() // unknown

	requestControl := (skillPossibleByte & 0xF0) != 0
	nextAttackPossible := (skillPossibleByte & 0x0F) != 0
	skillData := uint32(skill1) | uint32(skill2)<<8 | uint32(skill3)<<16 | uint32(skill4)<<24
	movePayload := append([]byte(nil), reader.GetRestAsBytes()...)
	packetTime := reader.Time

	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		return
	}

	inst, err := server.getPlayerInstance(conn, reader)
	if err != nil {
		plr.Send(packetMobEndControl(monster{spawnID: mobSpawnID}))
		return
	}

	inst.post(func() {
		mob, err := inst.lifePool.getMobFromID(mobSpawnID)
		if err != nil {
			plr.Send(packetMobEndControl(monster{spawnID: mobSpawnID}))
			return
		}

		payloadPacket := mpacket.Packet(movePayload)
		payloadReader := mpacket.NewReader(&payloadPacket, packetTime)
		moveData, finalData, _, _, valid := parseMobMovement(payloadReader, mob.pos.x, mob.pos.y)
		if !valid {
			log.Println("invalid mobControl data alignment")
			mp16 := int16(math.MaxInt16)
			if mob.mp < int32(math.MaxInt16) {
				mp16 = int16(mob.mp)
			}
			plr.Send(packetMobControlAcknowledge(mob.spawnID, moveID, false, mp16, mob.skillID, mob.skillLevel))
			return
		}

		moveBytes := generateMovementBytes(moveData)
		if !inst.lifePool.mobAcknowledge(mobSpawnID, plr, moveID, requestControl, nextAttackPossible, action, skillData, moveData, finalData, moveBytes) {
			if mob.controller == plr {
				mp16 := int16(math.MaxInt16)
				if mob.mp < int32(math.MaxInt16) {
					mp16 = int16(mob.mp)
				}
				plr.Send(packetMobControlAcknowledge(mob.spawnID, moveID, false, mp16, mob.skillID, mob.skillLevel))
			} else {
				plr.Send(packetMobEndControl(mob))
			}
		}
	})
}

func (server Server) mobDamagePlayer(conn mnet.Client, reader mpacket.Reader, mobAttack int8) {
	damage := reader.ReadInt32() // Damage amount
	healSkillID := int32(0)

	if damage < -1 {
		return
	}

	reducedDamage := damage

	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	field, ok := server.fields[plr.mapID]
	if !ok {
		return
	}

	inst, err := field.getInstance(plr.inst.id)
	if err != nil {
		return
	}

	var mob monster
	var mobSkillID, mobSkillLevel byte = 0, 0

	if mobAttack < -1 {
		mobSkillLevel = reader.ReadByte()
		mobSkillID = reader.ReadByte()
	} else {
		mobID := reader.ReadInt32()
		spawnID := reader.ReadInt32()
		stance := reader.ReadByte()
		reflected := reader.ReadByte()

		mob, err = inst.lifePool.getMobFromID(spawnID)
		if err != nil {
			return
		}

		if mob.id != mobID {
			return
		}

		reflectAction := byte(0)
		var reflectX, reflectY int16 = 0, 0

		if reflected > 0 {
			reflectAction = reader.ReadByte()
			reflectX, reflectY = reader.ReadInt16(), reader.ReadInt16()
		}

		// Magic guard dmg absorption
		if _, hasMagicGuard := plr.buffs.activeSkillLevels[int32(skill.MagicGuard)]; hasMagicGuard {
			skillData, err := nx.GetPlayerSkill(int32(skill.MagicGuard))
			if err == nil {
				if ps, ok := plr.skills[int32(skill.MagicGuard)]; ok && ps.Level > 0 {
					idx := int(ps.Level) - 1
					if idx < len(skillData) {
						absorbPercent := int32(skillData[idx].X)
						if absorbPercent > 0 {
							hpDamage, mpDamage := applyMagicGuardDamage(damage, int32(plr.mp), absorbPercent)
							if mpDamage > 0 {
								plr.giveMP(-int16(mpDamage))
							}

							damage = hpDamage
							reducedDamage = hpDamage
						}
					}
				}
			}
		}

		// Fighter / Page power guard - reflects damage back to mob
		powerGuardSkillID := int32(0)
		if _, hasPowerGuard := plr.buffs.activeSkillLevels[int32(skill.PowerGuard)]; hasPowerGuard {
			powerGuardSkillID = int32(skill.PowerGuard)
		} else if _, hasPagePowerGuard := plr.buffs.activeSkillLevels[int32(skill.PagePowerGuard)]; hasPagePowerGuard {
			powerGuardSkillID = int32(skill.PagePowerGuard)
		}

		if powerGuardSkillID > 0 {
			skillData, err := nx.GetPlayerSkill(powerGuardSkillID)
			if err == nil {
				if ps, ok := plr.skills[powerGuardSkillID]; ok && ps.Level > 0 {
					idx := int(ps.Level) - 1
					if idx < len(skillData) {
						reflectPercent := int32(skillData[idx].X)
						if reflectPercent > 0 {
							reflectedDamage := (damage * reflectPercent) / 100
							if reflectedDamage > mob.maxHP/2 {
								reflectedDamage = mob.maxHP / 2
							}
							if mob.boss {
								reflectedDamage /= 2
							}

							if reflectedDamage > 0 {
								inst.lifePool.mobDamaged(spawnID, plr, reflectedDamage)
								damage -= reflectedDamage
								if damage < 0 {
									damage = 0
								}
								reducedDamage = damage
							}
						}
					}
				}
			}
		}

		// BMS guards half the incoming damage and charges mesos from the reduced half.
		if _, hasMesoGuard := plr.buffs.activeSkillLevels[int32(skill.MesoGuard)]; hasMesoGuard {
			skillData, err := nx.GetPlayerSkill(int32(skill.MesoGuard))
			if err == nil {
				if ps, ok := plr.skills[int32(skill.MesoGuard)]; ok && ps.Level > 0 {
					idx := int(ps.Level) - 1
					if idx < len(skillData) {
						mesoRatio := int32(skillData[idx].X)
						if reduced, mesoCost := applyMesoGuardReduction(damage, plr.mesos, mesoRatio); mesoCost > 0 {
							plr.giveMesos(-mesoCost)
							damage = reduced
							reducedDamage = damage
						}
					}
				}
			}
		}

		if !plr.admin() {
			if mobAttack >= 0 && mobAttack < int8(len(mob.attacks)) {
				attackInfo := mob.attacks[mobAttack]
				if attackInfo.DeadlyAttack > 0 && plr.deadlyAttackActive && time.Now().UnixMilli()-plr.deadlyAttackTime <= 5000 {
					if plr.hp > 1 {
						plr.setHP(1)
					}
					if plr.mp > 1 {
						plr.setMP(1)
					}
					damage = 0
					reducedDamage = 0
					plr.deadlyAttackActive = false
				}
			}
			plr.damagePlayer(int16(damage))
		}

		inst.send(packetPlayerReceivedDmg(plr.ID, mobAttack, damage, reducedDamage, spawnID, mobID, healSkillID, stance, reflectAction, reflected, reflectX, reflectY))

		if mobAttack >= 0 && mobAttack < int8(len(mob.attacks)) {
			attackInfo := mob.attacks[mobAttack]
			if attackInfo.Disease > 0 && attackInfo.Level > 0 {
				mobSkillID = byte(attackInfo.Disease)
				mobSkillLevel = byte(attackInfo.Level)
			}
		}
	}
	if mobSkillID != 0 && mobSkillLevel != 0 {
		// Apply mob skill debuff to the player
		levels, err := nx.GetMobSkill(mobSkillID)
		if err == nil && int(mobSkillLevel) > 0 && int(mobSkillLevel) <= len(levels) {
			skillData := levels[mobSkillLevel-1]
			durationSec := int16(0)
			if skillData.Time > 0 {
				durationSec = int16(skillData.Time) // Time is already in seconds
			}
			plr.addMobDebuff(mobSkillID, mobSkillLevel, durationSec)
		}
	}

}

func (server Server) mobDistance(conn mnet.Client, reader mpacket.Reader) {
	log.Println("mobDistance")
	conn.Send(packetPlayerNoChange())
	/*
		ID := reader.ReadInt32()
		distance := reader.ReadInt32()

		This packet is to blow up mobs when player is near
	*/

}

func (server Server) mobHitByObstacle(conn mnet.Client, reader mpacket.Reader) {
	mobSpawnID := reader.ReadInt32()
	damage := reader.ReadInt32()
	if damage <= 0 {
		return
	}

	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	field, ok := server.fields[plr.mapID]
	if !ok {
		return
	}
	inst, err := field.getInstance(plr.inst.id)
	if err != nil {
		return
	}
	inst.post(func() {
		if _, err := inst.lifePool.getMobFromID(mobSpawnID); err == nil {
			inst.lifePool.mobDamaged(mobSpawnID, nil, damage)
		}
	})
}

func (server Server) mobHitByMob(conn mnet.Client, reader mpacket.Reader) {
	attackerSpawnID := reader.ReadInt32()
	targetSpawnID := reader.ReadInt32()

	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	field, ok := server.fields[plr.mapID]
	if !ok {
		return
	}
	inst, err := field.getInstance(plr.inst.id)
	if err != nil {
		return
	}
	inst.post(func() {
		attacker, err := inst.lifePool.getMobFromID(attackerSpawnID)
		if err != nil {
			return
		}
		target, err := inst.lifePool.getMobFromID(targetSpawnID)
		if err != nil || !target.damagedByMob {
			return
		}

		damage := attacker.paDamage - target.pdDamage/2
		if damage < 1 {
			damage = 1
		}
		inst.lifePool.mobDamaged(targetSpawnID, nil, damage)
	})
}

func (server Server) mobSelfDestruct(conn mnet.Client, reader mpacket.Reader) {
	mobSpawnID := reader.ReadInt32()

	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	field, ok := server.fields[plr.mapID]
	if !ok {
		return
	}
	inst, err := field.getInstance(plr.inst.id)
	if err != nil {
		return
	}
	inst.post(func() {
		mob, err := inst.lifePool.getMobFromID(mobSpawnID)
		if err != nil {
			return
		}
		if mob.selfDestruction&0x2 != 0 {
			inst.lifePool.removeMob(mobSpawnID, 0x1)
		}
	})
}

func (server Server) mobApplyCtrl(conn mnet.Client, reader mpacket.Reader) {
	mobSpawnID := reader.ReadInt32()
	priority := reader.ReadInt32()

	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	field, ok := server.fields[plr.mapID]
	if !ok {
		return
	}
	inst, err := field.getInstance(plr.inst.id)
	if err != nil {
		return
	}
	inst.post(func() {
		mob, err := inst.lifePool.getMobFromID(mobSpawnID)
		if err != nil {
			return
		}
		if !mob.firstAttack {
			return
		}

		if mob.controller == plr {
			inst.lifePool.mobs[mobSpawnID].ctrlPriority = priority
			return
		}

		if !mob.nextAttackPossible && inst.lifePool.mobs[mobSpawnID].ctrlPriority-20 > priority {
			inst.lifePool.mobs[mobSpawnID].setController(plr, false)
			inst.lifePool.mobs[mobSpawnID].ctrlPriority = priority
		}
	})
}

func playerSkillMobStatMask(skillID int32) (int32, bool) {
	switch skill.Skill(skillID) {
	case skill.Threaten:
		return skill.MobStat.PhysicalDefense | skill.MobStat.MagicDefense, true
	case skill.ArmorCrash:
		return skill.MobStat.PhysicalDefense, true
	case skill.PowerCrash:
		return skill.MobStat.PhysicalDamage, true
	case skill.MagicCrash:
		return skill.MobStat.MagicDefense, true
	case skill.Slow, skill.ILSlow:
		return skill.MobStat.Speed, true
	case skill.Seal, skill.ILSeal:
		return skill.MobStat.Seal, true
	case skill.ArrowBomb:
		return skill.MobStat.Stun, true
	case skill.ShadowWeb:
		return skill.MobStat.Web, true
	case skill.Doom:
		return skill.MobStat.Doom, true
	case skill.PoisonBreath:
		return skill.MobStat.Poison, true
	default:
		return 0, false
	}
}

func applyMesoGuardReduction(damage, mesos, mesoRatio int32) (int32, int32) {
	if damage <= 0 || mesoRatio <= 0 {
		return damage, 0
	}

	guardedDamage := damage / 2
	mesoCost := (guardedDamage * mesoRatio) / 100
	if mesos < mesoCost {
		guardedDamage = (100 * mesos) / mesoRatio
		mesoCost = (guardedDamage * mesoRatio) / 100
	}
	if guardedDamage <= 0 || mesoCost <= 0 {
		return damage, 0
	}

	return damage - guardedDamage, mesoCost
}

func getMortalBlowSkillData(plr *Player) (skillID int32, level byte, data nx.PlayerSkill, ok bool) {
	if plr == nil {
		return 0, 0, nx.PlayerSkill{}, false
	}

	for _, sid := range []int32{int32(skill.MortalBlow), int32(skill.SniperMortalBlow)} {
		ps, exists := plr.skills[sid]
		if !exists || ps.Level == 0 {
			continue
		}
		levels, err := nx.GetPlayerSkill(sid)
		if err != nil || int(ps.Level) > len(levels) {
			continue
		}
		return sid, ps.Level, levels[ps.Level-1], true
	}

	return 0, 0, nx.PlayerSkill{}, false
}

func tryApplyMortalBlow(pool *lifePool, plr *Player, attack attackInfo, option byte) {
	if pool == nil || plr == nil || option&byte(constant.AttackOptionMortalBlowProp) == 0 {
		return
	}

	mob, err := pool.getMobFromID(attack.spawnID)
	if err != nil || mob.boss || mob.hp <= 0 || mob.maxHP <= 0 {
		return
	}

	skillID, _, skillData, ok := getMortalBlowSkillData(plr)
	if !ok || skillData.Y <= 0 || skillData.X <= 0 {
		return
	}

	if mob.hp > (mob.maxHP*int32(skillData.X))/100 {
		return
	}
	if plr.randIntn(100) >= int(skillData.Y) {
		return
	}

	if plr.inst != nil {
		plr.inst.send(packetMobAffected(attack.spawnID, skillID, 0))
	}
	pool.mobDamaged(attack.spawnID, plr, mob.hp)
}

func applyDrainHeal(plr *Player, mob *monster, damageSum int32) {
	if plr == nil || mob == nil || damageSum <= 0 {
		return
	}

	ps, ok := plr.skills[int32(skill.Drain)]
	if !ok || ps.Level == 0 {
		return
	}
	levels, err := nx.GetPlayerSkill(int32(skill.Drain))
	if err != nil || int(ps.Level) > len(levels) {
		return
	}

	heal := (damageSum * int32(levels[ps.Level-1].X)) / 100
	maxHeal := int32(plr.effectiveMaxHP()) / 2
	if heal > maxHeal {
		heal = maxHeal
	}
	if heal > mob.maxHP {
		heal = mob.maxHP
	}
	if heal > 0 {
		plr.giveHP(int16(heal))
	}
}

func isFinalAttackSkillID(skillID int32) bool {
	switch skill.Skill(skillID) {
	case skill.FinalAttackSword, skill.FinalAttackAxe, skill.FinalAttackPageSword, skill.FinalAttackBluntWeapon,
		skill.SpearFinalAttack, skill.PolearmFinalAttack:
		return true
	default:
		return false
	}
}

func isFinalAttackWeaponAllowed(skillID int32, weaponType constant.WeaponType) bool {
	switch skill.Skill(skillID) {
	case skill.FinalAttackSword, skill.FinalAttackPageSword:
		return weaponType == constant.WeaponTypeSword1H || weaponType == constant.WeaponTypeSword2H
	case skill.FinalAttackAxe:
		return weaponType == constant.WeaponTypeAxe1H || weaponType == constant.WeaponTypeAxe2H
	case skill.FinalAttackBluntWeapon:
		return weaponType == constant.WeaponTypeBW1H || weaponType == constant.WeaponTypeBW2H
	case skill.SpearFinalAttack:
		return weaponType == constant.WeaponTypeSpear2
	case skill.PolearmFinalAttack:
		return weaponType == constant.WeaponTypePolearm2
	default:
		return false
	}
}

func (server Server) playerMeleeSkill(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		conn.Send(packetMessageRedText(err.Error()))
		plr.Send(packetPlayerNoChange())
		return
	}
	plr.clearPreparedSkill()
	data, valid, _ := getAttackInfo(reader, plr, attackMelee)

	if !valid {
		if plr != nil {
			plr.Send(packetPlayerNoChange())
		}
		return
	}

	field, ok := server.fields[plr.mapID]

	if !ok {
		plr.Send(packetPlayerNoChange())
		return
	}
	if isFinalAttackSkillID(data.skillID) && !isFinalAttackWeaponAllowed(data.skillID, constant.GetWeaponType(plr.getEquippedWeaponID())) {
		plr.Send(packetPlayerNoChange())
		return
	}

	inst, err := field.getInstance(plr.inst.id)

	if err != nil {
		conn.Send(packetMessageRedText(err.Error()))
		plr.Send(packetPlayerNoChange())
		return
	}

	err = plr.useSkill(data.skillID, data.skillLevel, data.projectileSlot, data.projectileID)
	if err != nil {
		if server.ac != nil {
			server.ac.LogSkillAbuseViolation(plr.accountID, data.skillID)
		}
		plr.Send(packetPlayerNoChange())
		return
	}

	if server.ac != nil && server.ac.LogAttackSpeedViolation(plr.accountID) {
		server.ac.IssueBan(plr.accountID, 24, "Attack speed hack detected", "", "")
		return
	}

	if server.shouldValidateAttackDamage() {
		calc := NewDamageCalculator(plr, &data, attackMelee)
		results := calc.ValidateAttack()
		server.validateAndApplyCriticals(conn, plr, &data, results)
	}
	logAttackApplied("melee", data.skillID, data.attackInfo)

	inst.sendExcept(packetSkillMelee(*plr, data), conn)

	if data.isMesoExplosion {
		server.handleMesoExplosion(plr, inst, data)
	} else {
		finisherUsed := byte(0)
		if plr.buffs != nil {
			switch skill.Skill(data.skillID) {
			case skill.SwordPanic, skill.AxePanic, skill.SwordComa, skill.AxeComa:
				finisherUsed = plr.buffs.ConsumeComboOrbs(true)
			}
		}
		for _, attack := range data.attackInfo {
			inst.lifePool.mobDamaged(attack.spawnID, plr, attack.damages...)
			if statMask, ok := playerSkillMobStatMask(data.skillID); ok {
				inst.lifePool.applyMobBuff(plr.ID, attack.spawnID, data.skillID, data.skillLevel, statMask, inst)
			}
		}
		if plr.buffs != nil && plr.buffs.HasSkillBuff(int32(skill.ComboAttack)) {
			switch skill.Skill(data.skillID) {
			case skill.SwordPanic, skill.AxePanic, skill.SwordComa, skill.AxeComa:
			default:
				if len(data.attackInfo) > 0 && finisherUsed == 0 {
					plr.buffs.GainComboOrb()
				}
			}
		}
	}

}

func (server *Server) validateAndApplyCriticals(conn mnet.Client, plr *Player, data *attackData, results [][]CalcHitResult) {
	for targetIdx, targetResults := range results {
		if targetIdx >= len(data.attackInfo) {
			continue
		}
		for hitIdx, result := range targetResults {
			if hitIdx >= len(data.attackInfo[targetIdx].damages) {
				continue
			}
			if data.attackInfo[targetIdx].damages[hitIdx] < 0 {
				data.attackInfo[targetIdx].damages[hitIdx] = 0
				if server.ac != nil {
					server.ac.LogDamageViolation(plr.accountID, result.ClientDamage, 0)
				}
				continue
			}

			data.attackInfo[targetIdx].isCritical[hitIdx] = result.IsCrit
			if attackDamageDebug {
				log.Printf("attack-validate skill=%d target=%d hit=%d client=%d valid=%v skipped=%v crit=%v max=%.0f tol=%.0f reason=%s", data.skillID, targetIdx, hitIdx, result.ClientDamage, result.IsValid, result.ValidationSkipped, result.IsCrit, result.MaxDamage, result.ToleranceMax, result.ValidationReason)
			}
			if result.ValidationSkipped {
				continue
			}
			if !result.IsValid {
				maxAllowed := int32(math.Ceil(result.ToleranceMax))
				if maxAllowed < 1 && result.ClientDamage > 0 && result.MaxDamage > 0 {
					maxAllowed = 1
				}
				data.attackInfo[targetIdx].damages[hitIdx] = maxAllowed

				log.Printf("Capped excessive damage from player %s (ID: %d): client=%d -> capped=%d, max=%.0f, toleranceMax=%.0f, skill=%d, reason=%s",
					plr.Name, plr.ID, result.ClientDamage, maxAllowed, result.MaxDamage, result.ToleranceMax, data.skillID, result.ValidationReason)

				if server.ac != nil {
					server.ac.LogDamageViolation(plr.accountID, result.ClientDamage, int32(result.MaxDamage))
				}
			}
		}
	}
}

func (server *Server) shouldValidateAttackDamage() bool {
	return server.autoBan && server.ac != nil
}

func (server Server) playerRangedSkill(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		conn.Send(packetMessageRedText(err.Error()))
		return
	}
	plr.clearPreparedSkill()
	data, valid, _ := getAttackInfo(reader, plr, attackRanged)

	if !valid {
		if plr != nil {
			plr.Send(packetPlayerNoChange())
		}
		return
	}

	field, ok := server.fields[plr.mapID]

	if !ok {
		plr.Send(packetPlayerNoChange())
		return
	}

	inst, err := field.getInstance(plr.inst.id)

	if err != nil {
		conn.Send(packetMessageRedText(err.Error()))
		plr.Send(packetPlayerNoChange())
		return
	}

	err = plr.useSkill(data.skillID, data.skillLevel, data.projectileSlot, data.projectileID)
	if err != nil {
		if server.ac != nil {
			server.ac.LogSkillAbuseViolation(plr.accountID, data.skillID)
		}
		plr.Send(packetPlayerNoChange())
		return
	}

	if server.ac != nil && server.ac.LogAttackSpeedViolation(plr.accountID) {
		server.ac.IssueBan(plr.accountID, 24, "Attack speed hack detected", "", "")
		return
	}

	if server.shouldValidateAttackDamage() {
		calc := NewDamageCalculator(plr, &data, attackRanged)
		results := calc.ValidateAttack()
		server.validateAndApplyCriticals(conn, plr, &data, results)
	}
	logAttackApplied("ranged", data.skillID, data.attackInfo)

	// if Player in party extract

	inst.sendExcept(packetSkillRanged(*plr, data), conn)

	for _, attack := range data.attackInfo {
		mob, err := inst.lifePool.getMobFromID(attack.spawnID)
		if err == nil {
			damageSum := int32(0)
			for _, dmg := range attack.damages {
				if dmg > 0 {
					damageSum += dmg
				}
			}
			inst.lifePool.mobDamaged(attack.spawnID, plr, attack.damages...)
			if data.skillID == int32(skill.Drain) {
				applyDrainHeal(plr, &mob, damageSum)
			}
			tryApplyMortalBlow(&inst.lifePool, plr, attack, data.option)
		} else {
			inst.lifePool.mobDamaged(attack.spawnID, plr, attack.damages...)
		}
		if statMask, ok := playerSkillMobStatMask(data.skillID); ok {
			inst.lifePool.applyMobBuff(plr.ID, attack.spawnID, data.skillID, data.skillLevel, statMask, inst)
		}
	}

}

func (server Server) playerMagicSkill(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		conn.Send(packetMessageRedText(err.Error()))
		return
	}
	plr.clearPreparedSkill()
	data, valid, _ := getAttackInfo(reader, plr, attackMagic)

	if !valid {
		if plr != nil {
			plr.Send(packetPlayerNoChange())
		}
		return
	}

	field, ok := server.fields[plr.mapID]

	if !ok {
		return
	}

	inst, err := field.getInstance(plr.inst.id)

	if err != nil {
		conn.Send(packetMessageRedText(err.Error()))
		return
	}

	err = plr.useSkill(data.skillID, data.skillLevel, data.projectileSlot, data.projectileID)
	if err != nil {
		if server.ac != nil {
			server.ac.LogSkillAbuseViolation(plr.accountID, data.skillID)
		}
		plr.Send(packetPlayerNoChange())
		return
	}

	if skill.Skill(data.skillID) == skill.PoisonMyst {
		skillData, err := nx.GetPlayerSkill(data.skillID)
		if err == nil && int(data.skillLevel) > 0 && int(data.skillLevel) <= len(skillData) {
			duration := skillData[data.skillLevel-1].Time
			magicAttack := int16(skillData[data.skillLevel-1].Mad)
			inst.mistPool.createMist(plr.ID, data.skillID, data.skillLevel, plr.pos, duration, true, magicAttack)
		}
	}

	if server.shouldValidateAttackDamage() {
		calc := NewDamageCalculator(plr, &data, attackMagic)
		results := calc.ValidateAttack()
		server.validateAndApplyCriticals(conn, plr, &data, results)
	}
	logAttackApplied("magic", data.skillID, data.attackInfo)

	inst.sendExcept(packetSkillMagic(*plr, data), conn)

	totalMPEaterGain := int32(0)
	if _, prop, percent, ok := plr.getMPEaterSkillData(); ok && len(data.attackInfo) > 0 && percent > 0 {
		perMobPercent := int32(math.Ceil(float64(percent) / float64(len(data.attackInfo))))
		for _, attack := range data.attackInfo {
			totalMPEaterGain += inst.lifePool.mobMPSteal(attack.spawnID, prop, perMobPercent)
		}
	}

	for _, attack := range data.attackInfo {
		inst.lifePool.mobDamaged(attack.spawnID, plr, attack.damages...)
		if statMask, ok := playerSkillMobStatMask(data.skillID); ok {
			inst.lifePool.applyMobBuff(plr.ID, attack.spawnID, data.skillID, data.skillLevel, statMask, inst)
		}
	}

	if totalMPEaterGain > 0 {
		newMP := int32(plr.mp) + totalMPEaterGain
		maxMP := int32(plr.effectiveMaxMP())
		if newMP > maxMP {
			newMP = maxMP
		}
		if newMP > int32(plr.mp) {
			plr.setMP(int16(newMP))
		}
	}

}

func (server *Server) handleMesoExplosion(plr *Player, inst *fieldInstance, data attackData) {
	removedSet := make(map[int32]struct{}, 16)
	removed := 0

	for _, at := range data.attackInfo {
		found := false
		for _, did := range at.mesoDropIDs {
			if drop, ok := inst.dropPool.drops[did]; ok && drop.mesos > 0 {
				if _, seen := removedSet[did]; !seen {
					inst.dropPool.removeDrop(4, did)
					removedSet[did] = struct{}{}
					removed++
				}
				found = true
			}
		}

		if at.spawnID != 0 && len(at.damages) > 0 && found {
			inst.lifePool.mobDamaged(at.spawnID, plr, at.damages...)
		}
	}
}

const (
	attackMelee = iota
	attackRanged
	attackMagic
	attackSummon
)

type attackInfo struct {
	spawnID                                                int32
	hitAction, foreAction, frameIndex, calcDamageStatIndex byte
	facesLeft                                              bool
	hitPosition, previousMobPosition                       pos
	hitDelay                                               int16
	hitCount                                               byte
	damages                                                []int32
	mesoDropIDs                                            []int32
	isCritical                                             []bool
}

type attackData struct {
	skillID, summonType, totalDamage, projectileID, clientTick int32
	isMesoExplosion, facesLeft                                 bool
	option, action, attackType                                 byte
	partyCount, targets, hits, skillLevel                      byte
	mesoKillDelay                                              int16
	projectileSlot                                             int16

	attackInfo []attackInfo
	playerPos  pos
}

func getAttackInfo(reader mpacket.Reader, player *Player, attackType int) (attackData, bool, string) {
	data := attackData{}

	if player == nil || player.hp == 0 {
		return data, false, "dead_or_missing_player"
	}

	if attackType != attackSummon {
		_ = reader.ReadByte() // leading byte/unknown
		tByte := reader.ReadByte()
		skillID := reader.ReadInt32()

		if _, ok := player.skills[skillID]; !ok && skillID != 0 {
			return data, false, "missing_skill"
		}

		data.skillID = skillID
		if data.skillID != 0 {
			data.skillLevel = player.skills[skillID].Level
		}

		data.isMesoExplosion = (skill.Skill(data.skillID) == skill.MesoExplosion)

		data.targets = tByte / 0x10
		data.hits = tByte % 0x10

		data.option = reader.ReadByte()

		tmp := reader.ReadByte()
		data.action = tmp & 0x7F
		data.facesLeft = (tmp >> 7) == 1
		_ = reader.ReadByte() // client RNG / checksum byte
		speedByte := reader.ReadByte()
		data.partyCount = speedByte >> 4
		data.attackType = speedByte & 0x0F
		data.clientTick = reader.ReadInt32()
		if attackType == attackRanged {
			projectileSlot := reader.ReadInt16()
			data.projectileSlot = projectileSlot
			_ = reader.ReadInt16()
			_ = reader.ReadByte()

			if projectileSlot != 0 {
				data.projectileID = -1
				for _, item := range player.use {
					if item.slotID == projectileSlot {
						data.projectileID = item.ID
						break
					}
				}
				if data.projectileID == -1 {
					return data, false, "missing_projectile"
				}
			} else {
				// No projectile slot given: must have Soul Arrow active
				hasSoulArrow := false
				if player.buffs != nil {
					if _, ok := player.buffs.activeSkillLevels[int32(skill.SoulArrow)]; ok {
						hasSoulArrow = true
					}
					if _, ok := player.buffs.activeSkillLevels[int32(skill.CBSoulArrow)]; ok {
						hasSoulArrow = true
					}
				}
				if !hasSoulArrow {
					return data, false, "missing_soul_arrow"
				}
				data.projectileID = -1
			}

		}

		// Parse per-target blocks (supports Meso Explosion per-target hit count)
		data.attackInfo = make([]attackInfo, data.targets)
		for i := byte(0); i < data.targets; i++ {
			ai := attackInfo{}
			ai.spawnID = reader.ReadInt32()
			ai.hitAction = reader.ReadByte()

			tmp := reader.ReadByte()
			ai.foreAction = tmp & 0x7F
			ai.facesLeft = (tmp >> 7) == 1
			ai.frameIndex = reader.ReadByte()

			ai.calcDamageStatIndex = reader.ReadByte()

			ai.hitPosition.x = reader.ReadInt16()
			ai.hitPosition.y = reader.ReadInt16()

			ai.previousMobPosition.x = reader.ReadInt16()
			ai.previousMobPosition.y = reader.ReadInt16()

			if data.isMesoExplosion {
				ai.hitCount = reader.ReadByte()
				ai.hitDelay = 0
			} else {
				ai.hitDelay = reader.ReadInt16()
				ai.hitCount = data.hits
			}

			if data.isMesoExplosion && ai.hitCount == 0 {
				rest := reader.GetRestAsBytes()
				peek := 24
				if len(rest) < peek {
					peek = len(rest)
				}
			}

			ai.damages = make([]int32, ai.hitCount)
			ai.isCritical = make([]bool, ai.hitCount)
			for j := byte(0); j < ai.hitCount; j++ {
				dmg := reader.ReadInt32()

				isCrit := player.rollCritical(attackType)
				ai.isCritical[j] = isCrit

				data.totalDamage += dmg
				ai.damages[j] = dmg
			}
			data.attackInfo[i] = ai
		}

		data.playerPos.x = reader.ReadInt16()
		data.playerPos.y = reader.ReadInt16()

		if data.isMesoExplosion {
			count := int(reader.ReadByte())
			for i := 0; i < count; i++ {
				objID := reader.ReadInt32()
				targetMask := reader.ReadByte()

				for tIdx := 0; tIdx < int(data.targets); tIdx++ {
					if (targetMask & (1 << uint(tIdx))) != 0 {
						data.attackInfo[tIdx].mesoDropIDs = append(data.attackInfo[tIdx].mesoDropIDs, objID)
					}
				}
			}
			data.mesoKillDelay = reader.ReadInt16()
		}

		reason, reject := shouldRejectAttackPacket(player, reader.Time, data.clientTick)
		if reject {
			return data, false, reason
		}
		player.lastAttackPacketTime = reader.Time
		player.lastAttackClientTick = data.clientTick

		return data, true, ""
	}

	// Summon attack parsing restored to the last known working server layout.
	data.summonType = reader.ReadInt32()
	stance := reader.ReadByte()
	extra := reader.ReadByte()
	data.action = stance
	data.hits = 1
	spawnID := int32(extra)

	rest := reader.GetRestAsBytes()
	delayIdx := -1
	for idx := 0; idx+5 < len(rest); idx++ {
		if rest[idx] == 0x64 && rest[idx+1] == 0x00 {
			delayIdx = idx
			break
		}
	}
	if delayIdx == -1 || delayIdx+6 > len(rest) {
		return data, false, "invalid_summon_attack_layout"
	}

	dmg := int32(rest[delayIdx+2]) |
		int32(rest[delayIdx+3])<<8 |
		int32(rest[delayIdx+4])<<16 |
		int32(rest[delayIdx+5])<<24

	isCrit := false

	data.attackInfo = []attackInfo{{
		spawnID:    spawnID,
		damages:    []int32{dmg},
		isCritical: []bool{isCrit},
	}}
	data.targets = 1
	data.totalDamage = dmg

	reason, reject := shouldRejectAttackPacket(player, reader.Time, data.clientTick)
	if reject {
		return data, false, reason
	}
	player.lastAttackPacketTime = reader.Time
	player.lastAttackClientTick = data.clientTick

	return data, true, ""
}

func (server *Server) npcMovement(conn mnet.Client, reader mpacket.Reader) {
	data := reader.GetRestAsBytes()
	id := reader.ReadInt32()

	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		return
	}

	field, ok := server.fields[plr.mapID]

	if !ok {
		return
	}

	inst, err := field.getInstance(plr.inst.id)

	if err != nil {
		return
	}

	inst.lifePool.npcAcknowledge(id, plr, data)
}

func (server *Server) npcChatStart(conn mnet.Client, reader mpacket.Reader) {
	npcSpawnID := reader.ReadInt32()
	unk := reader.ReadInt32()

	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	field, ok := server.fields[plr.mapID]
	if !ok {
		return
	}

	inst, err := field.getInstance(plr.inst.id)
	if err != nil {
		return
	}

	npcData, err := inst.lifePool.getNPCFromSpawnID(npcSpawnID)
	if err != nil {
		return
	}
	// Start npc session
	var controller *npcChatController

	if program, ok := server.npcScriptStore.scripts[strconv.Itoa(int(npcData.id))]; ok {
		controller, err = createNpcChatController(npcData.id, strconv.Itoa(int(npcData.id)), conn, program, plr, server)
	} else {
		if program, ok := server.npcScriptStore.scripts["default"]; ok {
			controller, err = createNpcChatController(npcData.id, "default", conn, program, plr, server)
		}
	}

	if controller == nil {
		log.Printf("npcChatStart failed: npcID=%d spawnID=%d unk=%d err=no script", npcData.id, npcSpawnID, unk)
		return
	}
	if err != nil {
		log.Println("script init:", err)
	}

	server.npcChat[conn] = controller
	server.updateNPCInteractionMetric(1)

	// Run the script. If it returns true, chat flow ended.
	if ended := controller.run(); ended {
		delete(server.npcChat, conn)
		server.updateNPCInteractionMetric(-1)
	}
}

func (server *Server) npcChatContinue(conn mnet.Client, reader mpacket.Reader) {
	if dialog, ok := server.questDialogs[conn]; ok {
		lastMsg := reader.ReadByte()
		action := reader.ReadByte()
		selection := -1
		if len(reader.GetRestAsBytes()) > 0 {
			selection = int(reader.ReadByte())
		}

		plr, err := server.players.GetFromConn(conn)
		if err != nil || dialog.handle(server, conn, plr, action, selection) {
			delete(server.questDialogs, conn)
		}
		_ = lastMsg
		return
	}

	if _, ok := server.npcChat[conn]; !ok {
		return
	}
	controller := server.npcChat[conn]
	controller.clearUserInput()

	terminate := false

	lastMsg := reader.ReadByte()
	action := reader.ReadByte()
	if action == 0 {
		terminate = true
	} else if action == 255 {
		controller.stateTracker.popState()
	} else if lastMsg == 3 {
		controller.stateTracker.addState(npcStringInputState)
		controller.stateTracker.inputs = append(controller.stateTracker.inputs, reader.ReadString(reader.ReadInt16()))
	} else {
		selection := int32(-1)
		if len(reader.GetRestAsBytes()) > 0 {
			selection = int32(reader.ReadByte())
		}

		switch lastMsg {
		case 0:
			controller.stateTracker.addState(npcNextState)
		case 1, 2:
			controller.stateTracker.addState(npcYesState)
		case 4, 5, 6:
			controller.stateTracker.addState(npcSelectionState)
			if selection >= 0 {
				controller.stateTracker.selections = append(controller.stateTracker.selections, selection)
			}
		default:
			if selection >= 0 {
				controller.stateTracker.addState(npcSelectionState)
				controller.stateTracker.selections = append(controller.stateTracker.selections, selection)
			} else {
				controller.stateTracker.addState(npcNextState)
			}
		}
	}

	if terminate {
		delete(server.npcChat, conn)
		server.updateNPCInteractionMetric(-1)
	} else if controller.run() {
		delete(server.npcChat, conn)
		server.updateNPCInteractionMetric(-1)
	}
}

func (server *Server) npcShop(conn mnet.Client, reader mpacket.Reader) {
	getInventoryID := func(id int32) byte {
		return byte(id / 1000000)
	}
	isRechargeable := func(itemID int32) bool {
		base := itemID / 10000
		return base == 207 || base == 233
	}

	// ShopRes codes (aligned with client-side enum)
	const (
		shopBuySuccess byte = iota
		shopBuyNoStock
		shopBuyNoMoney
		shopBuyUnknown
		shopSellSuccess
		shopSellNoStock
		shopSellIncorrectRequest
		shopSellUnknown
		shopRechargeSuccess
		shopRechargeNoStock
		shopRechargeNoMoney
		shopRechargeIncorrectRequest
		shopRechargeUnknown
	)

	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	switch reader.ReadByte() {
	case 0: // Buy
		index := reader.ReadInt16()
		itemID := reader.ReadInt32()
		amount := reader.ReadInt16()

		if amount < 1 {
			plr.Send(packetNpcShopResult(shopBuyUnknown))
			return
		}
		controller, ok := server.npcChat[conn]
		if !ok || controller == nil {
			plr.Send(packetNpcShopResult(shopBuyUnknown))
			return
		}
		goods := controller.goods
		if int(index) < 0 || int(index) >= len(goods) {
			plr.Send(packetNpcShopResult(shopBuyUnknown))
			return
		}
		entry := goods[index]
		if len(entry) < 1 || entry[0] != itemID {
			plr.Send(packetNpcShopResult(shopBuyUnknown))
			return
		}

		meta, nxErr := nx.GetItem(itemID)
		if nxErr != nil {
			plr.Send(packetNpcShopResult(shopBuyUnknown))
			return
		}

		var price int32
		if len(entry) >= 2 {
			price = entry[1]
		} else {
			price = meta.Price
		}

		if isRechargeable(itemID) {
			if amount != 1 || price == 0 {
				plr.Send(packetNpcShopResult(shopBuyUnknown))
				return
			}
		}
		if meta.InvTabID == 1 && amount != 1 {
			plr.Send(packetNpcShopResult(shopBuyUnknown))
			return
		}

		totalCost := int64(price) * int64(amount)
		if totalCost < 0 || int64(plr.mesos) < totalCost {
			plr.Send(packetNpcShopResult(shopBuyNoMoney))
			if totalCost < 0 && server.ac != nil {
				server.ac.LogInvalidTradeViolation(plr.accountID, fmt.Sprintf("Buy overflow: price=%d, amount=%d, total=%d", price, amount, totalCost))
			}
			return
		}

		newItem, mkErr := createAverageItemFromID(itemID, amount)
		if mkErr != nil {
			plr.Send(packetNpcShopResult(shopBuyUnknown))
			return
		}
		if isRechargeable(itemID) {
			newItem.amount = plr.getRechargeableSlotMax(itemID)
		}
		if _, err := plr.GiveItem(newItem); err != nil {
			plr.Send(packetNpcShopResult(shopBuyUnknown))
			return
		}

		plr.giveMesos(int32(-totalCost))
		plr.Send(packetNpcShopResult(shopBuySuccess))

	case 1: // Sell
		slotPos := reader.ReadInt16()
		itemID := reader.ReadInt32()
		amount := reader.ReadInt16()
		if amount < 1 {
			plr.Send(packetNpcShopResult(shopSellIncorrectRequest))
			if server.ac != nil {
				server.ac.LogInvalidTradeViolation(plr.accountID, fmt.Sprintf("Invalid sell amount: %d", amount))
			}
			return
		}

		meta, nxErr := nx.GetItem(itemID)
		if nxErr != nil {
			plr.Send(packetNpcShopResult(shopSellUnknown))
			return
		}

		invID := getInventoryID(itemID)
		sellAmount := amount
		if isRechargeable(itemID) {
			useItem := plr.findUseItemBySlot(slotPos)
			if useItem == nil || useItem.ID != itemID || useItem.amount <= 0 {
				plr.Send(packetNpcShopResult(shopSellIncorrectRequest))
				return
			}
			sellAmount = useItem.amount
		}

		if _, remErr := plr.takeItem(itemID, slotPos, sellAmount, invID); remErr != nil {
			plr.Send(packetNpcShopResult(shopSellIncorrectRequest))
			if server.ac != nil {
				server.ac.LogInvalidTradeViolation(plr.accountID, fmt.Sprintf("Selling item not owned: ID=%d", itemID))
			}
			return
		}

		var payout int64
		if meta.InvTabID == 1 {
			payout = int64(meta.Price)
		} else {
			payout = int64(meta.Price) * int64(sellAmount)
		}
		if payout < 0 {
			plr.Send(packetNpcShopResult(shopSellIncorrectRequest))
			if server.ac != nil {
				server.ac.LogInvalidTradeViolation(plr.accountID, fmt.Sprintf("Sell overflow: price=%d, amount=%d, total=%d", meta.Price, sellAmount, payout))
			}
			return
		}

		plr.giveMesos(int32(payout))
		plr.Send(packetNpcShopResult(shopSellSuccess))

	case 2: // Recharge
		slotPos := reader.ReadInt16()

		it := plr.findUseItemBySlot(slotPos)
		if it == nil || !isRechargeable(it.ID) {
			plr.Send(packetNpcShopResult(shopRechargeIncorrectRequest))
			return
		}

		controller, ok := server.npcChat[conn]
		if !ok || controller == nil {
			plr.Send(packetNpcShopResult(shopRechargeUnknown))
			return
		}
		found := false
		for _, g := range controller.goods {
			if len(g) > 0 && g[0] == it.ID {
				found = true
				break
			}
		}
		if !found {
			plr.Send(packetNpcShopResult(shopRechargeIncorrectRequest))
			return
		}

		meta, nxErr := nx.GetItem(it.ID)
		if nxErr != nil {
			plr.Send(packetNpcShopResult(shopRechargeUnknown))
			return
		}

		slotMax := plr.getRechargeableSlotMax(it.ID)
		if slotMax <= 0 || it.amount < 0 || it.amount >= slotMax {
			plr.Send(packetNpcShopResult(shopRechargeIncorrectRequest))
			return
		}

		baseToFill := int(slotMax - it.amount)

		if baseToFill <= 0 {
			plr.Send(packetNpcShopResult(shopRechargeIncorrectRequest))
			return
		}

		unitPrice := meta.UnitPrice
		if unitPrice <= 0 {
			plr.Send(packetNpcShopResult(shopRechargeIncorrectRequest))
			return
		}

		cost := int(math.Ceil(unitPrice * float64(baseToFill)))
		if cost < 0 || int(plr.mesos) < cost {
			plr.Send(packetNpcShopResult(shopRechargeNoMoney))
			return
		}

		it.amount = slotMax
		plr.updateItemStack(*it, false)
		plr.giveMesos(int32(-cost))
		plr.Send(packetNpcShopResult(shopRechargeSuccess))

	case 3: // Close
		if _, ok := server.npcChat[conn]; ok {
			delete(server.npcChat, conn)
			server.updateNPCInteractionMetric(-1)
		}
	}
}

func (server Server) roomWindow(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		return
	}
	if plr.storeBankOpen {
		server.handleStoreBankWindow(plr, &reader)
		return
	}

	field, ok := server.fields[plr.mapID]

	if !ok {
		return
	}

	inst, err := field.getInstance(plr.inst.id)
	pool := inst.roomPool

	if err != nil {
		return
	}
	operation := reader.ReadByte()
	logMerchantRoom := func(string) {}
	currentRoom, _ := pool.getPlayerRoom(plr.ID)
	if shop, ok := currentRoom.(*merchantRoom); ok {
		if server.handleMerchantRoomOperation(plr, pool, shop, operation, &reader, logMerchantRoom) {
			return
		}
	} else {
		switch operation {
		case merchantReqSilent27, merchantReqPutItem, merchantReqBuyItem, merchantReqTakeItemBack, merchantReqGoOut, merchantReqArrangeItem, merchantReqWithdrawAll, merchantReqWithdrawCash:
			return
		}
	}

	switch operation {
	case constant.MiniRoomCreate:
		switch roomType := reader.ReadByte(); roomType {
		case constant.MiniRoomTypeOmok:
			name := reader.ReadString(reader.ReadInt16())

			var password string
			if reader.ReadBool() {
				password = reader.ReadString(reader.ReadInt16())
			}

			boardType := reader.ReadByte()

			r := newOmokRoom(inst.nextID(), name, password, boardType)

			if r.addPlayer(plr) {
				err = pool.addRoom(r)

				if err != nil {
					log.Println(err)
				}
			}
		case constant.MiniRoomTypeMatchCards:
			name := reader.ReadString(reader.ReadInt16())

			var password string
			if reader.ReadBool() {
				password = reader.ReadString(reader.ReadInt16())
			}

			boardType := reader.ReadByte()

			r := newMemoryRoom(inst.nextID(), name, password, boardType)

			if r.addPlayer(plr) {
				err = pool.addRoom(r)

				if err != nil {
					log.Println(err)
				}
			}
		case constant.MiniRoomTypeTrade:
			var inviteTargetID int32
			if len(reader.GetRestAsBytes()) >= 4 {
				inviteTargetID = reader.ReadInt32()
			}

			r := newTradeRoom(inst.nextID())

			if r.addPlayer(plr) {
				err = pool.addRoom(r)

				if err != nil {
					log.Println(err)
					return
				}

				if inviteTargetID != 0 {
					if target, inviteErr := inst.getPlayerFromID(inviteTargetID); inviteErr == nil {
						r.sendInvite(target)
					} else {
						plr.Send(packetRoomTradeRequireSameMap())
					}
				}
			}
		case constant.MiniRoomTypePlayerShop:
			title := reader.ReadString(reader.ReadInt16())
			isPrivate := reader.ReadBool()
			_ = reader.ReadInt16() // type of shop?
			objID := reader.ReadInt32()

			r := newShopRoom(objID, title, isPrivate)

			if r.addPlayer(plr) {
				err = pool.addRoom(r)

				if err != nil {
					log.Println(err)
				}
			}
		case constant.MiniRoomTypeEntrustedShop:
			title := reader.ReadString(reader.ReadInt16())
			_ = reader.ReadBool()
			_ = reader.ReadInt16()
			_ = reader.ReadInt32()

			if _, err := server.createMerchant(plr, title); err != nil {
				plr.Send(packetPlayerNoChange())
			}
		default:
			log.Println("Unknown room type", roomType)
		}
	case constant.MiniRoomInvite:
		id := reader.ReadInt32()

		plr2, err := inst.getPlayerFromID(id)

		if err != nil {
			plr.Send(packetRoomTradeRequireSameMap())
			return
		}

		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if trade, valid := r.(*tradeRoom); valid {
			trade.sendInvite(plr2)
		}
	case constant.MiniRoomDeclineInvite:
		id := reader.ReadInt32()
		code := reader.ReadByte()

		r, err := pool.getRoom(id)

		if err != nil {
			return
		}

		if trade, valid := r.(*tradeRoom); valid {
			trade.reject(code, plr.Name)
		}
	case constant.MiniRoomEnter:
		id := reader.ReadInt32()

		r, err := pool.getRoom(id)

		if err != nil {
			plr.Send(packetRoomTradeRequireSameMap())
			return
		}

		if reader.ReadBool() {
			password := reader.ReadString(reader.ReadInt16())

			if game, valid := r.(gameRoomer); valid {
				if !game.checkPassword(password, plr) {
					return
				}
			}
		}

		r.addPlayer(plr)

		if _, valid := r.(gameRoomer); valid {
			pool.updateGameBox(r)
		}
	case constant.MiniRoomChat:
		msg := reader.ReadString(reader.ReadInt16())

		if len(msg) > 0 {
			r, err := pool.getPlayerRoom(plr.ID)

			if err != nil {
				return
			}

			r.chatMsg(plr, msg)
		}
	case constant.MiniRoomOpen:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if shop, valid := r.(*shopRoom); valid {
			shop.open = true
			pool.updateGameBox(r)
		} else if shop, valid := r.(*merchantRoom); valid {
			shop.mu.Lock()
			alreadyVisible := shop.npcSpawnID != 0
			shop.npcSpawnID = shop.ownerPlayerID
			shop.mu.Unlock()
			if _, err := common.DB.Exec("UPDATE merchant_shops SET npcSpawnID=?, lastTouchedAt=? WHERE id=?", shop.ownerPlayerID, time.Now().UnixMilli(), shop.shopID); err != nil {
				log.Printf("merchant: open update failed shop=%d err=%v", shop.shopID, err)
			}
			if !alreadyVisible {
				inst.send(packetEmployeeEnterField(shop))
			} else {
				inst.send(packetEmployeeMiniRoomBalloon(shop))
			}
		}

	case constant.MiniRoomLeave:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		switch room := r.(type) {
		case gameRoomer:
			room.kickPlayer(plr, 0x0)

			if r.closed() {
				err = pool.removeRoom(r.id())
				if err != nil {
					log.Println(err)
				}
			} else {
				pool.updateGameBox(r)
			}

		case *tradeRoom:
			room.removePlayer(plr)
			err = pool.removeRoom(room.roomID)
			if err != nil {
				log.Println(err)
			}

		case *shopRoom:
			if plr.ID == room.ownerID() {
				room.closeShop(constant.MiniRoomClosed)
				if err := pool.removeRoom(room.roomID); err != nil {
					log.Println(err)
				}
				return
			}

			room.removePlayer(plr)

			if room.closed() {
				room.closeShop(constant.MiniRoomClosed)
				if err := pool.removeRoom(room.roomID); err != nil {
					log.Println(err)
				}
			}
		case *merchantRoom:
			room.removePlayer(plr)
			if room.closed() {
				if err := pool.removeRoom(room.roomID); err != nil {
					log.Println(err)
				}
			}
		}

	case constant.MiniRoomTradePutItem:
		invType := reader.ReadByte()
		invSlot := reader.ReadInt16()
		amount := reader.ReadInt16()
		tradeSlot := reader.ReadByte()

		item, err := plr.getItem(invType, invSlot)
		if err != nil || item.amount < amount {
			plr.Send(packetPlayerNoChange())
			return
		}

		if r, err := pool.getPlayerRoom(plr.ID); err == nil {
			if tr, ok := r.(*tradeRoom); ok {
				if !tr.canInsertItem(plr.ID, tradeSlot) {
					plr.Send(packetPlayerNoChange())
					return
				}

				if item.isRechargeable() {
					amount = item.amount
					plr.removeItem(item, false)
				} else {
					_, err = plr.takeItem(item.ID, invSlot, amount, invType)
					if err != nil {
						plr.Send(packetPlayerNoChange())
						return
					}
				}

				newItem := item
				newItem.amount = amount

				if !tr.insertItem(tradeSlot, plr.ID, newItem) {
					_, _ = plr.GiveItem(newItem)
					plr.Send(packetPlayerNoChange())
					return
				}
			}
		}

	case constant.MiniRoomTradePutMesos:
		amount := reader.ReadInt32()

		if plr.mesos < amount {
			plr.Send(packetPlayerNoChange())
			return
		}

		plr.takeMesos(amount)

		if r, err := pool.getPlayerRoom(plr.ID); err == nil {
			if tr, ok := r.(*tradeRoom); ok {
				tr.updateMesos(amount, plr.ID)
			}
		}

	case constant.MiniRoomTradeAccept:
		if r, err := pool.getPlayerRoom(plr.ID); err == nil {
			if tr, ok := r.(*tradeRoom); ok {
				if tr.acceptTrade(plr) {
					err = pool.removeRoom(tr.roomID)

					if err != nil {
						log.Println(err)
					}
				}
			}
		}

	case constant.RoomRequestTie:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(gameRoomer); valid {
			game.requestTie(plr)
		}
	case constant.RoomRequestTieResult:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(gameRoomer); valid {
			tie := reader.ReadBool()
			game.requestTieResult(tie, plr)

			if r.closed() {
				err = pool.removeRoom(r.id())

				if err != nil {
					log.Println(err)
				}
			} else {
				pool.updateGameBox(r)
			}
		}
	case constant.RoomForfeit:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(gameRoomer); valid {
			game.forfeit(plr)

			if r.closed() {
				err = pool.removeRoom(r.id())

				if err != nil {
					log.Println(err)
				}
			} else {
				pool.updateGameBox(r)
			}
		}
	case constant.RoomRequestUndo:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(*omokRoom); valid {
			game.requestUndo(plr)
		}
	case constant.RoomRequestUndoResult:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(*omokRoom); valid {
			undo := reader.ReadBool()
			game.requestUndoResult(undo, plr)
		}
	case constant.RoomRequestExitDuringGame:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(gameRoomer); valid {
			game.requestExit(true, plr)
		}
	case constant.RoomUndoRequestExit:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(gameRoomer); valid {
			game.requestExit(false, plr)
		}
	case constant.RoomReadyButtonPressed:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(gameRoomer); valid {
			game.ready(plr)
		}
	case constant.RoomUnready:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(gameRoomer); valid {
			game.unready(plr)
		}
	case constant.RoomOwnerExpell:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(gameRoomer); valid {
			game.expel()
			pool.updateGameBox(r)
		}
	case constant.RoomGameStart:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(gameRoomer); valid {
			game.start()
			pool.updateGameBox(r)
		}
	case constant.RoomChangeTurn:
		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(gameRoomer); valid {
			game.changeTurn()
		}
	case constant.RoomPlacePiece:
		x := reader.ReadInt32()
		y := reader.ReadInt32()
		piece := reader.ReadByte()

		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(*omokRoom); valid {
			if game.placePiece(x, y, piece, plr) {
				pool.updateGameBox(r)
			}

			if r.closed() {
				err = pool.removeRoom(game.roomID)

				if err != nil {
					log.Println(err)
				}
			}
		}
	case constant.RoomSelectCard:
		turn := reader.ReadByte()
		cardID := reader.ReadByte()

		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		if game, valid := r.(*memoryRoom); valid {
			if game.selectCard(turn, cardID, plr) {
				pool.updateGameBox(r)
			}

			if r.closed() {
				err = pool.removeRoom(game.roomID)

				if err != nil {
					log.Println(err)
				}
			}
		}
	case constant.MiniRoomAddShopItem:
		logMerchantRoom("add-shop-item")
		invType := reader.ReadByte()
		invSlot := reader.ReadInt16()
		bundles := reader.ReadInt16()
		bundleAmount := reader.ReadInt16()
		price := reader.ReadInt32()

		r, err := pool.getPlayerRoom(plr.ID)
		if err != nil {
			return
		}
		item, err := plr.getItem(invType, invSlot)
		if err != nil {
			plr.Send(packetPlayerNoChange())
			return
		}

		success := false
		switch shop := r.(type) {
		case *shopRoom:
			if shop.ownerID() != plr.ID {
				return
			}
			success = shop.addItem(item, bundles, bundleAmount, price)
			if success {
				shop.send(packetRoomShopRefresh(shop))
			}
		default:
			return
		}

		if !success {
			plr.Send(packetShopItemResult(constant.PlayerShopNotEnoughInStock))
		}

	case constant.MiniRoomBuyShopItem:
		logMerchantRoom("buy-shop-item")
		shopSlot := reader.ReadByte()
		quantity := reader.ReadInt16()

		r, err := pool.getPlayerRoom(plr.ID)

		if err != nil {
			return
		}

		switch shop := r.(type) {
		case *shopRoom:
			if shop.ownerID() == plr.ID {
				return
			}

			if !shop.checkOpen() {
				return
			}

			errMsg, bought := shop.buyItem(shopSlot, quantity, plr.ID)
			if bought && errMsg == 0 {
				shop.sendToOwner(packetRoomShopSoldItem(shopSlot, quantity, plr.Name))
				shop.send(packetRoomShopRefresh(shop))

				if len(shop.items) == 0 {
					shop.closeShop(constant.MiniRoomClosed)
					if err := pool.removeRoom(shop.id()); err != nil {
						log.Println(err)
					}
					return
				}
			} else {
				plr.Send(packetShopItemResult(errMsg))
			}
		default:
			return
		}

	case constant.MiniRoomMoveItemShopToInv:
		logMerchantRoom("move-item-shop-to-inv")
		shopSlot := byte(reader.ReadInt16())

		r, err := pool.getPlayerRoom(plr.ID)
		if err != nil {
			return
		}
		switch shop := r.(type) {
		case *shopRoom:
			if shop.ownerID() != plr.ID {
				return
			}
			if remove := shop.removeItem(shopSlot); remove {
				shop.send(packetRoomShopRemoveItem(byte(len(shop.items)), int16(shopSlot)))
			} else {
				plr.Send(packetShopItemResult(constant.PlayerShopNotEnoughInStock))
			}
		default:
			return
		}

	default:
		log.Println("Unknown room operation", operation)
	}
}

func (server *Server) handleMerchantRoomOperation(plr *Player, pool roomPool, shop *merchantRoom, operation byte, reader *mpacket.Reader, logf func(string)) bool {
	switch operation {
	case merchantReqPutItem:
		logf("entrusted-put-item")
		invType := reader.ReadByte()
		invSlot := reader.ReadInt16()
		bundles := reader.ReadInt16()
		bundleAmount := reader.ReadInt16()
		price := reader.ReadInt32()
		item, err := plr.getItem(invType, invSlot)
		if err != nil {
			plr.Send(packetPlayerNoChange())
			return true
		}
		if shop.ownerID() != plr.ID {
			return true
		}
		if shop.addItem(plr, item, bundles, bundleAmount, price) {
			pkt := packetMerchantItemListUpdate(shop.pendingMesos, shop.items)
			plr.Send(pkt)
		} else {
			plr.Send(packetShopItemResult(constant.PlayerShopNotEnoughInStock))
			plr.Send(packetPlayerNoChange())
		}
		return true

	case merchantReqBuyItem:
		logf("entrusted-buy-item")
		shopSlot := reader.ReadByte()
		quantity := reader.ReadInt16()
		errMsg, bought := shop.buyItem(plr, shopSlot, quantity)
		if bought && errMsg == 0 {
			if len(shop.items) == 0 {
				_ = shop.autoCloseSoldOut(server, constant.MiniRoomClosed)
			} else {
				shop.send(packetMerchantItemListUpdate(shop.pendingMesos, shop.items))
			}
		} else {
			plr.Send(packetShopItemResult(errMsg))
		}
		return true

	case merchantReqSilent27:
		logf("entrusted-silent-27")
		return true

	case merchantReqTakeItemBack:
		logf("entrusted-take-item-back")
		shopSlot := byte(reader.ReadInt16())
		if shop.ownerID() != plr.ID {
			return true
		}
		if remove := shop.removeItem(plr, shopSlot); remove {
			plr.Send(packetMerchantItemListUpdate(shop.pendingMesos, shop.items))
		} else {
			plr.Send(packetShopItemResult(constant.PlayerShopNotEnoughInStock))
		}
		return true

	case merchantReqGoOut:
		logf("entrusted-go-out")
		shop.removePlayer(plr)
		return true

	case merchantReqArrangeItem:
		logf("entrusted-arrange-item")
		if shop.ownerID() == plr.ID {
			_ = shop.withdrawMoneyNoPacket(plr)
			plr.Send(packetMerchantArrangeResult(shop.pendingMesos))
		}
		return true

	case merchantReqWithdrawAll:
		logf("entrusted-withdraw-all")
		if shop.ownerID() == plr.ID {
			if !shop.withdrawMoneyNoPacket(plr) {
				plr.Send(packetMerchantWithdrawAllResult(1))
				return true
			}
			if shop.closeAndBank(server, plr, constant.MiniRoomClosed) {
				plr.Send(packetMerchantWithdrawAllResult(0))
			}
		}
		return true

	case merchantReqWithdrawCash:
		logf("entrusted-withdraw-cash")
		if shop.ownerID() == plr.ID {
			if shop.withdrawMoney(plr) {
				plr.Send(packetMerchantWithdrawMoney())
			}
		}
		return true
	}

	return false
}

func (server *Server) handleStoreBankWindow(plr *Player, reader *mpacket.Reader) {
	if plr == nil {
		return
	}
	action := reader.ReadByte()
	switch action {
	case storeBankReqOpenPreview:
		shopID, mesos, closedAt, _, err := merchantLoadRetrievalRecord(plr.ID)
		if err != nil || shopID == 0 || shopID != plr.storeBankShopID {
			plr.Send(packetStoreBankStatus(0, 0, true))
			return
		}
		days, fee := merchantStoreBankFee(closedAt, mesos)
		plr.Send(packetStoreBankFee(days, fee))

	case storeBankReqRetrieve:
		shopID, mesos, closedAt, items, err := merchantLoadRetrievalRecord(plr.ID)
		if err != nil || shopID == 0 || shopID != plr.storeBankShopID {
			plr.Send(packetStoreBankStatus(0, 0, true))
			return
		}
		_, fee := merchantStoreBankFee(closedAt, mesos)
		if fee > mesos {
			plr.Send(packetStoreBankResult(storeBankResultNoServiceFee))
			return
		}
		withdrawMesos := mesos - fee
		if int64(plr.mesos)+int64(withdrawMesos) > math.MaxInt32 {
			plr.Send(packetStoreBankResult(storeBankResultTooMuchMeso))
			return
		}
		if !canReceiveMerchantItems(plr, items) {
			plr.Send(packetStoreBankResult(storeBankResultFullInv))
			return
		}
		for _, si := range items {
			if si == nil {
				continue
			}
			give := si.item
			if give.isRechargeable() {
				give.amount = si.bundleAmount
			} else {
				give.amount = si.bundles * si.bundleAmount
			}
			if _, err := plr.GiveItem(give); err != nil {
				plr.Send(packetStoreBankResult(storeBankResultFullInv))
				return
			}
		}
		if withdrawMesos > 0 {
			plr.giveMesos(withdrawMesos)
		}
		if _, err := common.DB.Exec("DELETE FROM merchant_shops WHERE id=?", shopID); err != nil {
			log.Printf("merchant: storebank delete failed shop=%d err=%v", shopID, err)
		}
		plr.storeBankShopID = 0
		plr.storeBankOpen = false
		plr.Send(packetStoreBankResult(storeBankResultSuccess))

	case storeBankReqClose:
		plr.storeBankShopID = 0
		plr.storeBankNpcID = 0
		plr.storeBankOpen = false
		plr.Send(packetStoreBankForceClose())
	}
}

func (server *Server) playerUseStoreBank(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	if !plr.storeBankOpen {
		return
	}
	server.handleStoreBankWindow(plr, &reader)
}

func (server *Server) guildManagement(conn mnet.Client, reader mpacket.Reader) {
	op := reader.ReadByte()

	switch op {
	case constant.GuildCreateDialogue:
		guildName := reader.ReadString(reader.ReadInt16())

		if len(guildName) < 4 || len(guildName) > 12 {
			conn.Send(packetGuildProblemOccurred())
			return
		}

		guildCount := 0
		err := common.DB.QueryRow("SELECT count(*) FROM guilds where Name=? AND worldID=?", guildName, conn.GetWorldID()).Scan(&guildCount)

		if err != nil {
			log.Fatal(err)
		}

		if guildCount > 0 {
			conn.Send(packetGuildNameInUse())
			return
		}

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.party == nil {
			return
		}

		guild := createGuildContract(guildName, int32(plr.worldID), &server.players, plr)

		if guild == nil {
			return
		}

		server.guilds[guild.id] = guild
	case constant.GuildInvite:
		invitee := reader.ReadString(reader.ReadInt16())

		var playerID int32
		var guildID sql.NullInt32
		var worldID byte
		var channelID int8

		query := "SELECT ID, guildID, worldID, channelID FROM characters WHERE Name=?"
		row, err := common.DB.Query(query, invitee)

		if err != nil {
			log.Fatal(err)
		}

		defer row.Close()

		for row.Next() {
			row.Scan(&playerID, &guildID, &worldID, &channelID)
		}

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.guild == nil {
			return // cannot invite someone if not in guild
		}

		if guildID.Valid {
			plr.Send(packetGuildAlreadyJoined())
			return
		}

		count := 0
		query = "SELECT count(*) FROM guild_invites WHERE playerID=?"
		err = common.DB.QueryRow(query, playerID).Scan(&count)

		if err != nil {
			log.Fatal(err)
		}

		if count != 0 {
			plr.Send(packetGuildInviteeHasAnother(invitee))
			return
		}

		if worldID != plr.worldID {
			plr.Send(packetMessageRedText("Could not find Player"))
			return
		}

		query = "INSERT INTO guild_invites (playerID, guildID, inviter) VALUES (?, ?, ?)"
		_, err = common.DB.Exec(query, playerID, plr.guild.id, plr.Name)

		if err != nil {
			log.Fatal(err)
		}

		server.world.Send(internal.PacketGuildInvite(plr.guild.id, plr.Name, invitee))
	case constant.GuildAcceptInvite:
		guildID := reader.ReadInt32()
		playerID := reader.ReadInt32()

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.ID != playerID {
			return // cannot join the guild on someone else's behalf
		}

		query := "DELETE FROM guild_invites WHERE playerID=? AND guildID=?"

		if _, err := common.DB.Exec(query, playerID, guildID); err != nil {
			log.Fatal(err)
		}

		server.world.Send(internal.PacketGuildInviteAccept(playerID, guildID, plr.Name, int32(plr.job), int32(plr.level), true, 5))
	case constant.GuildLeave:
		playerID := reader.ReadInt32()
		name := reader.ReadString(reader.ReadInt16())

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.guild.isMaster(plr) {
			server.world.Send(internal.PacketGuildDisband(plr.guild.id))
		} else {
			server.world.Send(internal.PacketGuildRemovePlayer(plr.guild.id, playerID, name, false))
		}
	case constant.GuildExpel:
		playerID := reader.ReadInt32()
		name := reader.ReadString(reader.ReadInt16())

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		server.world.Send(internal.PacketGuildRemovePlayer(plr.guild.id, playerID, name, true))
	case constant.GuildNoticeChange:
		notice := reader.ReadString(reader.ReadInt16())
		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		server.world.Send(internal.PacketGuildUpdateNotice(plr.guild.id, notice))
	case constant.GuildUpdateTitleNames:
		master := reader.ReadString(reader.ReadInt16())
		jrMaster := reader.ReadString(reader.ReadInt16())
		member1 := reader.ReadString(reader.ReadInt16())
		member2 := reader.ReadString(reader.ReadInt16())
		member3 := reader.ReadString(reader.ReadInt16())

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.guild == nil {
			return
		}

		server.world.Send(internal.PacketGuildTitlesChange(plr.guild.id, master, jrMaster, member1, member2, member3))
	case constant.GuildRankChange:
		playerID := reader.ReadInt32()
		rank := reader.ReadByte()

		if rank < 1 || rank > 5 {
			return
		}

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.guild != nil {
			server.world.Send(internal.PacketGuildRankUpdate(plr.guild.id, playerID, rank))
		}
	case constant.GuildEmblemChange:
		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.guild == nil || !plr.guild.isMaster(plr) {
			return
		}

		logoBg := reader.ReadInt16()
		logoBgColour := reader.ReadByte()
		logo := reader.ReadInt16()
		logoColour := reader.ReadByte()

		plr.giveMesos(-1e6)

		server.world.Send(internal.PacketGuildUpdateEmblem(plr.guild.id, logoBg, logo, logoBgColour, logoColour))
	case constant.GuildContractSign:
		id := reader.ReadInt32()
		accepted := reader.ReadBool()

		plr, err := server.players.GetFromConn(conn)

		if err != nil {
			return
		}

		if plr.guild == nil {
			return
		}

		if accepted {
			success := plr.guild.signContract(id)

			if success {
				server.guilds[plr.guild.id] = plr.guild
			}
		} else {
			plr, err := plr.guild.players.GetFromID(plr.guild.playerID[0]) // master will always be the first Player when creating a guild

			if err != nil {
				return
			}

			guildID := plr.guild.id

			for _, id := range plr.guild.playerID {
				member, err := server.players.GetFromID(id)

				if err != nil {
					continue
				}

				member.guild = nil
			}

			plr.Send(packetGuildContractDisagree())
			delete(server.guilds, guildID)
		}
	default:
		log.Println("Unknown guild operation", op, reader)
	}
}

func (server *Server) playerUseSack(conn mnet.Client, reader mpacket.Reader) {
	_ = reader.ReadInt32() // leading tick/unknown int
	slot := reader.ReadInt16()
	itemID := reader.ReadInt32()

	plr, err := server.players.GetFromConn(conn)

	if err != nil {
		return
	}

	sack, err := plr.takeItem(itemID, slot, 1, 2)

	if err != nil {
		log.Println("Could not find sack")
		return
	}

	if len(sack.spawnMobs) > 0 {
		p := int32(plr.randIntn(100))

		for mobID, prob := range sack.spawnMobs {
			if prob >= p {
				summonType := constant.MobSummonTypePoof

				switch mobID {
				case constant.MobBalrog:
					summonType = constant.MobSummonTypeJrBalrog
				}

				plr.inst.lifePool.spawnMobFromID(mobID, plr.pos, false, true, true, summonType, plr.ID)
			}
		}
	}
}

func getAffectedPartyMembers(p *party, src *Player, affected byte) []*Player {
	if p == nil || src == nil {
		return nil
	}

	var total byte
	for i := 0; i < constant.MaxPartySize; i++ {
		if p.players[i] != nil {
			total++
		}
	}

	ret := make([]*Player, 0, constant.MaxPartySize)

	for i := 0; i < constant.MaxPartySize; i++ {
		idx := i + 1
		mask := partyMemberMaskForIndex(idx, total)
		if (affected & mask) == 0 {
			continue
		}

		member := p.players[i]
		if member == nil {
			continue
		}

		// Must be same map and same instance
		if member.mapID != src.mapID {
			continue
		}
		if member.inst == nil || src.inst == nil || member.inst.id != src.inst.id {
			continue
		}

		// Exclude self
		if member.ID == src.ID {
			continue
		}

		ret = append(ret, member)
	}

	return ret
}

func skillAffectsMobInRange(origin pos, mob *monster, skillData nx.PlayerSkill) bool {
	if mob == nil {
		return false
	}
	minX := origin.x + int16(skillData.Lt.X)
	maxX := origin.x + int16(skillData.Rb.X)
	if minX > maxX {
		minX, maxX = maxX, minX
	}
	minY := origin.y + int16(skillData.Lt.Y)
	maxY := origin.y + int16(skillData.Rb.Y)
	if minY > maxY {
		minY, maxY = maxY, minY
	}
	return mob.pos.x >= minX && mob.pos.x <= maxX && mob.pos.y >= minY && mob.pos.y <= maxY
}

func calculateHealUndeadDamage(plr *Player, mob *monster, skillID int32, skillLevel byte) int32 {
	if plr == nil || mob == nil {
		return 0
	}
	data := attackData{
		skillID:    skillID,
		skillLevel: skillLevel,
		targets:    1,
		hits:       1,
		attackInfo: []attackInfo{{spawnID: mob.spawnID, damages: []int32{1}, isCritical: []bool{false}}},
	}
	calc := NewDamageCalculator(plr, &data, attackMagic)
	rangeData := calc.CalculateBaseDamageRange(mob, 0)
	if !rangeData.Valid {
		return 0
	}
	minDmg, maxDmg := calc.ApplySkillModifiers(rangeData.Min, rangeData.Max, calc.GetElementAmplification(), mob)
	defRatioMin, defRatioMax := calc.CalculateDefenseReductionBounds(mob)
	if defRatioMax > 0 {
		minDmg *= math.Max(0, 1.0-defRatioMax)
		maxDmg *= math.Max(0, 1.0-defRatioMin)
	}
	if minDmg < 1 {
		minDmg = 1
	}
	if maxDmg < 1 {
		maxDmg = 1
	}
	if minDmg > maxDmg {
		minDmg = maxDmg
	}
	dmg := int32(math.Floor((minDmg + maxDmg) / 2.0))
	if dmg < 1 {
		dmg = 1
	}
	return dmg
}

func (server *Server) applyHealUndeadDamage(plr *Player, skillID int32, skillLevel byte, skillData nx.PlayerSkill) {
	if plr == nil || plr.inst == nil || skillData.MobCount <= 0 {
		return
	}
	targeted := 0
	for _, mob := range plr.inst.lifePool.mobs {
		if mob == nil || mob.hp <= 0 || !mob.undead || !skillAffectsMobInRange(plr.pos, mob, skillData) {
			continue
		}
		dmg := calculateHealUndeadDamage(plr, mob, skillID, skillLevel)
		if dmg <= 0 {
			continue
		}
		plr.inst.lifePool.mobDamaged(mob.spawnID, plr, dmg)
		targeted++
		if targeted >= int(skillData.MobCount) {
			break
		}
	}
}

func isPartySkillRequest(skillID int32) bool {
	switch skill.Skill(skillID) {
	case skill.Haste, skill.BanditHaste,
		skill.Bless, skill.IronWill, skill.Rage,
		skill.Meditation, skill.ILMeditation,
		skill.MesoUp, skill.HolySymbol, skill.HyperBody,
		skill.Heal, skill.Dispel, skill.Resurrection:
		return true
	default:
		return false
	}
}

func (server *Server) playerSpecialSkill(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	// Dead players cannot cast
	if plr.hp == 0 {
		plr.Send(packetPlayerNoChange())
		return
	}

	_ = reader.ReadInt32() // update_time
	skillID := reader.ReadInt32()
	skillLevel := reader.ReadByte()
	partyMask := byte(0)
	delay := int16(0)
	targetIDs := make([]int32, 0)

	if isPartySkillRequest(skillID) && len(reader.GetRestAsBytes()) > 2 {
		partyMask = reader.ReadByte()
		if len(reader.GetRestAsBytes()) >= 2 {
			delay = reader.ReadInt16()
		}
	}

	if !isPartySkillRequest(skillID) && len(reader.GetRestAsBytes()) > 2 {
		targetCount := int(reader.ReadByte())
		targetIDs = make([]int32, 0, targetCount)
		for i := 0; i < targetCount && len(reader.GetRestAsBytes()) >= 4; i++ {
			targetIDs = append(targetIDs, reader.ReadInt32())
		}
	}

	if !isPartySkillRequest(skillID) && len(reader.GetRestAsBytes()) == 2 {
		delay = reader.ReadInt16()
	}

	// Validate the Player owns the skill and level does not exceed learned level
	ps, ok := plr.skills[skillID]
	if !ok || skillLevel == 0 || skillLevel > ps.Level {
		plr.Send(packetPlayerNoChange())
		return
	}
	switch skill.Skill(skillID) {
	case skill.Haste, skill.BanditHaste, skill.Bless, skill.IronWill, skill.Rage,
		skill.Meditation, skill.ILMeditation, skill.MesoUp, skill.HolySymbol, skill.HyperBody, skill.NimbleBody:
		plr.addBuff(skillID, skillLevel, delay)
		sendPrimaryRemoteSkillAnimation(plr, skillID, skillLevel)

		// Apply to eligible party members in same map/instance per mask
		if plr.party != nil {
			affected := getAffectedPartyMembers(plr.party, plr, partyMask)
			for _, member := range affected {
				if member == nil {
					continue
				}

				member.addForeignBuff(member.ID, skillID, skillLevel, delay)
				sendSecondarySkillAnimation(member, skillID, skillLevel)
			}
		}
	case skill.SuperGMHaste, skill.SuperGMBless, skill.SuperGMHolySymbol:
		plr.addBuff(skillID, skillLevel, delay)
		sendPrimaryRemoteSkillAnimation(plr, skillID, skillLevel)

		// Apply buff to the entire map
		for _, member := range plr.inst.players {
			if member.ID == plr.ID {
				continue
			}
			member.addForeignBuff(member.ID, skillID, skillLevel, delay)
			sendSecondarySkillAnimation(member, skillID, skillLevel)
		}
	case skill.SuperGMResurrection:
		sendPrimarySkillAnimation(plr, skillID, skillLevel)

		for _, member := range plr.inst.players {
			if member.ID == plr.ID {
				continue
			}
			if member.hp == 0 {
				member.Send(packetPlayerEffectSkill(true, skillID, skillLevel))
				member.setHP(member.maxHP)
			}
		}

	case skill.SuperGMHealDispell:
		sendPrimarySkillAnimation(plr, skillID, skillLevel)

		plr.buffs.cureAllDebuffs()
		plr.setHP(plr.maxHP)
		plr.setMP(plr.maxMP)

		for _, member := range plr.inst.players {
			if member.ID == plr.ID {
				continue
			}
			member.Send(packetPlayerEffectSkill(true, skillID, skillLevel))
			member.setHP(member.maxHP)
			member.setMP(member.maxMP)
			member.buffs.cureAllDebuffs()
		}

	case skill.Dispel:
		sendPrimarySkillAnimation(plr, skillID, skillLevel)
		plr.buffs.cureAllDebuffs()

		if plr.party != nil {
			affected := getAffectedPartyMembers(plr.party, plr, partyMask)
			for _, member := range affected {
				if member == nil {
					continue
				}

				member.Send(packetPlayerEffectSkill(true, skillID, skillLevel))
				member.buffs.cureAllDebuffs()
			}
		}

	case skill.Heal:
		sendPrimarySkillAnimation(plr, skillID, skillLevel)

		// Get skill data for recovery rate percentage
		skillData, err := nx.GetPlayerSkill(skillID)
		if err != nil {
			break
		}

		idx := int(skillLevel) - 1
		if idx < 0 || idx >= len(skillData) {
			break
		}

		recoveryRate := float64(skillData[idx].Hp) / 100.0 // Convert percentage to decimal

		// Count targets (caster + alive party members in range)
		targets := []*Player{plr} // Include caster
		if plr.party != nil {
			affected := getAffectedPartyMembers(plr.party, plr, partyMask)
			for _, member := range affected {
				if member != nil && member.hp > 0 {
					targets = append(targets, member)
				}
			}
		}

		numTargets := len(targets)

		// Calculate target multiplier: 1.5 + 5/(number of targets)
		targetMultiplier := 1.5 + (5.0 / float64(numTargets))

		// Heal formula components from caster's stats
		intStat := float64(plr.intt)
		lukStat := float64(plr.luk)

		// Calculate MIN and MAX heal amounts
		// MAX = (INT * 1.2 + LUK) * RecoveryRate * TargetMultiplier
		// MIN = (INT * 0.3 + LUK) * RecoveryRate * TargetMultiplier
		maxHeal := int16((intStat*1.2 + lukStat) * recoveryRate * targetMultiplier)
		minHeal := int16((intStat*0.3 + lukStat) * recoveryRate * targetMultiplier)

		// Ensure min/max are valid
		if minHeal < 1 {
			minHeal = 1
		}
		if maxHeal < minHeal {
			maxHeal = minHeal
		}

		// Apply healing to all targets with randomized amounts
		for _, target := range targets {
			// Generate random heal amount between min and max
			if target.hp <= 0 {
				continue
			}
			healAmount := minHeal
			if maxHeal > minHeal {
				healAmount = minHeal + int16(plr.randIntn(int(maxHeal-minHeal+1)))
			}

			if healAmount > 0 {
				target.giveHP(healAmount)
				if target.ID != plr.ID {
					sendSecondarySkillAnimation(target, skillID, skillLevel)
				}
			}
		}
		server.applyHealUndeadDamage(plr, skillID, skillLevel, skillData[idx])

	case skill.Resurrection:
		sendPrimarySkillAnimation(plr, skillID, skillLevel)

		if plr.party != nil {
			affected := getAffectedPartyMembers(plr.party, plr, partyMask)
			for _, member := range affected {
				if member == nil {
					continue
				}

				if member.hp == 0 {
					member.Send(packetPlayerEffectSkill(true, skillID, skillLevel))
					member.setHP(member.maxHP)
				}
			}
		}

	// Nimble feet and recovery beginner skills with cooldown
	case skill.NimbleFeet, skill.Recovery:
		plr.addBuff(skillID, skillLevel, delay)
		sendPrimaryRemoteSkillAnimation(plr, skillID, skillLevel)
		// Send cooldown packet for beginner skills
		if skillData, ok := plr.skills[skillID]; ok {
			plr.Send(packetPlayerSkillCooldown(skillID, skillData.CooldownTime))
			// Start timer to clear the cooldown when it expires
			go func(sid int32, cooldownTime int16, inst *fieldInstance) {
				time.Sleep(time.Duration(cooldownTime) * time.Second)
				// Use dispatch pattern for thread safety
				if inst != nil && inst.dispatch != nil && plr != nil {
					inst.dispatch <- func() {
						plr.Send(packetPlayerSkillCooldown(sid, 0))
					}
				}
			}(skillID, skillData.CooldownTime, plr.inst)
		}

	case skill.DarkSight,
		skill.MagicGuard,
		skill.PowerGuard, skill.PagePowerGuard,
		skill.ComboAttack,
		skill.Invincible,
		skill.SoulArrow, skill.CBSoulArrow,
		skill.ShadowPartner,
		skill.MesoGuard,
		skill.SwordBooster, skill.AxeBooster, skill.PageSwordBooster, skill.BwBooster,
		skill.SpearBooster, skill.PolearmBooster,
		skill.BowBooster, skill.CrossbowBooster,
		skill.ClawBooster, skill.DaggerBooster,
		skill.SpellBooster, skill.ILSpellBooster,
		// GM Hide (mapped to invincible bit)
		skill.SuperGMHide:
		plr.addBuff(skillID, skillLevel, delay)
		sendPrimaryRemoteSkillAnimation(plr, skillID, skillLevel)

	case skill.Threaten,
		skill.Slow, skill.ILSlow,
		skill.MagicCrash,
		skill.PowerCrash,
		skill.ArmorCrash,
		skill.ILSeal, skill.Seal,
		skill.ShadowWeb,
		skill.Doom:

		sendPrimarySkillAnimation(plr, skillID, skillLevel)

		if statMask, ok := playerSkillMobStatMask(skillID); ok && plr.inst != nil {
			for _, mobID := range targetIDs {
				plr.inst.lifePool.applyMobBuff(plr.ID, mobID, skillID, skillLevel, statMask, plr.inst)
			}
		}

	case skill.MysticDoor:
		createMysticDoor(plr, skillID, skillLevel)

	case skill.Chakra:
		if !plr.hasPreparedSkill(skillID, 2*time.Second) {
			plr.Send(packetPlayerNoChange())
			return
		}
		skillData, err := nx.GetPlayerSkill(skillID)
		if err != nil {
			plr.clearPreparedSkill()
			plr.Send(packetPlayerNoChange())
			return
		}
		idx := int(skillLevel) - 1
		if idx < 0 || idx >= len(skillData) {
			plr.clearPreparedSkill()
			plr.Send(packetPlayerNoChange())
			return
		}
		if int32(plr.hp)*2 >= int32(plr.effectiveMaxHP()) {
			plr.clearPreparedSkill()
			plr.Send(packetPlayerNoChange())
			return
		}
		if err := plr.useSkill(skillID, skillLevel, 0, 0); err != nil {
			plr.clearPreparedSkill()
			plr.Send(packetPlayerNoChange())
			return
		}
		heal := (int32(plr.effectiveMaxHP()) * int32(skillData[idx].Y)) / 100
		if heal > 0 {
			plr.giveHP(int16(heal))
		}
		plr.preparedSkillID = 0
		plr.preparedSkillAt = 0
		sendPrimarySkillAnimation(plr, skillID, skillLevel)

	case skill.SummonDragon,
		skill.SilverHawk, skill.GoldenEagle,
		skill.Puppet, skill.SniperPuppet:

		isPuppet := (skill.Skill(skillID) == skill.Puppet || skill.Skill(skillID) == skill.SniperPuppet)

		spawn := plr.pos

		if isPuppet {
			desiredX := plr.pos.x
			if (plr.stance & 0x01) == 0 {
				desiredX += 200 // facing right
			} else {
				desiredX -= 200 // facing left
			}
			if fld, ok := server.fields[plr.mapID]; ok {
				if inst, err := fld.getInstance(plr.inst.id); err == nil {
					snapped := inst.fhHist.getFinalPosition(newPos(desiredX, plr.pos.y, 0))
					spawn = snapped
				}
			}
		}

		summ := &summon{
			OwnerID:    plr.ID,
			SkillID:    skillID,
			Level:      skillLevel,
			Pos:        spawn,
			Stance:     0,
			Foothold:   spawn.foothold,
			IsPuppet:   isPuppet,
			SummonType: 0,
		}

		if isPuppet {
			if data, err := nx.GetPlayerSkill(skillID); err == nil {
				idx := int(skillLevel) - 1
				if idx >= 0 && idx < len(data) {
					summ.HP = int(data[idx].X)
				}
			}
		}

		plr.addSummon(summ)
		plr.addBuff(skillID, skillLevel, delay)
		sendPrimarySkillAnimation(plr, skillID, skillLevel)

	default:
		plr.addBuff(skillID, skillLevel, delay)
		sendPrimarySkillAnimation(plr, skillID, skillLevel)
	}

	// Apply MP cost/cooldown, if any (reuses the same flow as attack skills).
	plr.useSkill(skillID, skillLevel, 0, 0)
	plr.Send(packetPlayerNoChange()) // catch all for things like GM teleport
}

func (server *Server) playerStopSkill(conn mnet.Client, reader mpacket.Reader) {
	skillID := reader.ReadInt32()

	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	if skill.Skill(skillID) == skill.Chakra {
		plr.clearPreparedSkill()
	}
	if plr.buffs == nil {
		return
	}

	cb := plr.buffs

	cb.expireBuffNow(skillID)
	cb.plr.inst = plr.inst
	cb.AuditAndExpireStaleBuffs()
}

func (server *Server) playerPrepareSkill(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	if len(reader.GetRestAsBytes()) >= 4 {
		_ = reader.ReadInt32()
	}
	if len(reader.GetRestAsBytes()) < 4 {
		return
	}
	skillID := reader.ReadInt32()

	if skill.Skill(skillID) != skill.Chakra {
		return
	}
	plr.setPreparedSkill(skillID)
}

func (server *Server) playerCancelBuff(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil || plr.buffs == nil {
		return
	}

	cb := plr.buffs

	const grace = 1500 * time.Millisecond
	now := time.Now().Add(grace).UnixMilli()

	// Collect all timed sources that should be expired by server clock
	toExpire := make([]int32, 0, len(cb.expireAt))
	for src, ts := range cb.expireAt {
		if ts > 0 && ts <= now {
			toExpire = append(toExpire, src)
		}
	}

	for _, src := range toExpire {
		cb.expireBuffNow(src)
	}

	// Final sweep for any edge cases
	cb.plr.inst = plr.inst
	cb.AuditAndExpireStaleBuffs()
}

func (server Server) playerSummonMove(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	summonID := reader.ReadInt32()
	summ := plr.getSummon(summonID)
	if summ == nil || summ.IsPuppet {
		plr.Send(packetPlayerNoChange())
		return
	}

	moveData, finalData, _, _, valid := parseMovement(reader)

	moveBytes := generateMovementBytes(moveData)

	summ.Pos = pos{x: finalData.x, y: finalData.y}
	summ.Stance = finalData.stance
	summ.Foothold = finalData.foothold

	field, ok := server.fields[plr.mapID]
	if !ok {
		plr.Send(packetPlayerNoChange())
		return
	}
	inst, err := field.getInstance(plr.inst.id)
	if err != nil {
		plr.Send(packetPlayerNoChange())
		return
	}

	inst.sendExcept(packetSummonMove(plr.ID, summonID, summ.Pos, moveBytes), conn)
	if !valid {
		log.Println("unknown playerSummonMove data")
		inst.sendExcept(packetPlayerNoChange(), conn)
	}
}

func (server *Server) playerSummonDamage(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	summonID := reader.ReadInt32()
	summ := plr.getSummon(summonID)
	if summ == nil || !summ.IsPuppet {
		return
	}

	_ = int8(reader.ReadByte())
	damage := reader.ReadInt32()
	mobID := reader.ReadInt32()
	_ = reader.ReadByte()

	field, ok := server.fields[plr.mapID]
	if ok {
		if inst, e := field.getInstance(plr.inst.id); e == nil {
			inst.sendExcept(packetSummonDamage(plr.ID, summonID, damage, mobID), conn)
		}
	}

	if summ.HP-int(damage) < 0 {
		plr.buffs.expireBuffNow(summ.SkillID)
	} else {
		summ.HP -= int(damage)
	}
}

func (server *Server) playerSummonAttack(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	data, valid, _ := getAttackInfo(reader, plr, attackSummon)
	if !valid || len(data.attackInfo) == 0 {
		if plr != nil {
			plr.Send(packetPlayerNoChange())
		}
		return
	}
	summ := plr.getSummon(data.summonType)
	if summ == nil || summ.IsPuppet {
		return
	}

	field, ok := server.fields[plr.mapID]
	if !ok {
		return
	}
	inst, err := field.getInstance(plr.inst.id)
	if err != nil {
		return
	}

	if server.shouldValidateAttackDamage() {
		calc := NewDamageCalculator(plr, &data, attackSummon)
		results := calc.ValidateAttack()
		server.validateAndApplyCriticals(conn, plr, &data, results)
	}
	logAttackApplied("summon", data.skillID, data.attackInfo)

	mobDamages := make(map[int32][]int32, len(data.attackInfo))
	for _, at := range data.attackInfo {
		if at.spawnID <= 0 || len(at.damages) == 0 {
			continue
		}

		criticalDamages := make([]int32, len(at.damages))
		for idx, dmg := range at.damages {
			if idx < len(at.isCritical) && at.isCritical[idx] {
				criticalDamages[idx] = int32(uint32(dmg) | 0x80000000)
			} else {
				criticalDamages[idx] = dmg
			}
		}
		mobDamages[at.spawnID] = append(mobDamages[at.spawnID], criticalDamages...)
	}
	if len(mobDamages) == 0 {
		return
	}

	anim := data.action
	if anim == 0 && len(data.attackInfo) > 0 {
		anim = data.attackInfo[0].frameIndex
	}

	inst.sendExcept(packetSummonAttack(plr.ID, data.summonType, anim, byte(len(mobDamages)), mobDamages), conn)
	for spawnID, damages := range mobDamages {
		for _, d := range damages {
			if d > 0 {
				inst.lifePool.mobDamaged(spawnID, plr, d)
			}
		}
	}
}

func (server *Server) playerQuestOperation(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	act := reader.ReadByte()
	questID := reader.ReadInt16()
	rest := reader.GetRestAsBytes()

	switch act {
	case constant.QuestStarted:
		if !plr.tryStartQuest(questID) {
			plr.Send(packetPlayerNoChange())
		}
	case constant.QuestCompleted:
		rewardSelection := -1
		if len(rest) >= 4 {
			rewardSelection = int(int32(binary.LittleEndian.Uint32(rest[len(rest)-4:])))
		}
		if !plr.tryCompleteQuestSelection(questID, rewardSelection) {
			plr.Send(packetPlayerNoChange())
		}
	case constant.QuestForfeit:
		plr.quests.remove(questID)
		deleteQuest(plr.ID, questID)
		clearQuestMobKills(plr.ID, questID)
		plr.Send(packetQuestRemove(questID))
	case constant.QuestLostItem:
		count := reader.ReadInt16()
		questItem := reader.ReadInt16()
		if count > 0 {
			if it, err := CreateItemFromID(int32(questItem), count); err == nil {
				_, _ = plr.GiveItem(it)
			} else {
				log.Printf("[QuestPkt] lostItem give failed: err=%v", err)
			}
		} else if count < 0 {
			if !plr.removeItemsByID(int32(questItem), int32(-count), false) {
				log.Printf("[QuestPkt] lostItem remove failed: Item=%d need=%d", questItem, -count)
			}
		}
	case constant.QuestOpeningScript, constant.QuestCompleteScript:
		templateID := int32(0)
		if len(rest) >= 4 {
			templateID = int32(binary.LittleEndian.Uint32(rest[:4]))
		}
		dialog := openQuestDialog(plr, templateID)
		if dialog == nil {
			plr.Send(packetPlayerNoChange())
			return
		}
		if act == constant.QuestOpeningScript {
			filtered := dialog.entries[:0]
			for _, entry := range dialog.entries {
				if entry.kind == questDialogStart {
					filtered = append(filtered, entry)
				}
			}
			dialog.entries = filtered
		} else {
			filtered := dialog.entries[:0]
			for _, entry := range dialog.entries {
				if entry.kind != questDialogStart {
					filtered = append(filtered, entry)
				}
			}
			dialog.entries = filtered
		}
		if len(dialog.entries) == 0 {
			plr.Send(packetPlayerNoChange())
			return
		}
		if len(dialog.entries) == 1 {
			dialog.active = &dialog.entries[0]
		}
		server.questDialogs[conn] = dialog
		dialog.start(plr)

	default:
		log.Println("Unknown quest operation type:", act)
	}
}

func (server *Server) playerFame(conn mnet.Client, reader mpacket.Reader) {
	source, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	targetID := reader.ReadInt32()
	up := reader.ReadBool()

	if targetID == source.ID {
		return
	}

	target, err := server.players.GetFromID(targetID)
	if err != nil || target == nil || target.mapID != source.mapID {
		source.Send(packetFameError(constant.FameIncorrectUser))
		return
	}

	if source.level < 15 {
		source.Send(packetFameError(constant.FameUnderLevel))
		return
	}

	if fameHasRecentActivity(source.ID, 24*time.Hour) {
		source.Send(packetFameError(constant.FameThisDay))
		return
	}

	if fameHasRecentActivity(source.ID, 30*24*time.Hour) {
		source.Send(packetFameError(constant.FameThisMonth))
		return
	}

	delta := int16(1)
	if !up {
		delta = -1
	}
	target.setFame(target.fame + delta)

	if err := fameInsertLog(source.ID, target.ID); err != nil {
		log.Println("fameInsertLog:", err)
	}

	target.Send(packetFameNotifyVictim(source.Name, up))
	source.Send(packetFameNotifySource(target.Name, up, int32(target.fame)))
}

func (server *Server) playerHitReactor(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	spawnID := reader.ReadInt32()
	_ = reader.ReadInt32() // stance
	_ = reader.ReadInt16() // delay

	if plr.event != nil && plr.mapID == 990000300 {
		if reactor, ok := plr.inst.reactorPool.reactors[spawnID]; ok && reactor.name != "statuegate" {
			props := plr.inst.properties
			status, _ := props["stage1status"].(string)
			phase, _ := props["stage1phase"].(int)
			if phase == 0 {
				if v, ok := props["stage1phase"].(float64); ok {
					phase = int(v)
				} else {
					phase = 1
				}
			}
			expected := phase + 3
			appendValue := func(key, value string) string {
				current, _ := props[key].(string)
				if current == "" {
					return value
				}
				return current + "," + value
			}
			countVals := func(s string) int {
				if s == "" {
					return 0
				}
				return len(strings.Split(s, ","))
			}

			if status == "display" {
				displayCount, _ := props["stage1displaycount"].(int)
				if displayCount == 0 {
					if v, ok := props["stage1displaycount"].(float64); ok {
						displayCount = int(v)
					}
				}
				displayCount++
				props["stage1displaycount"] = displayCount
				if displayCount >= expected {
					props["stage1status"] = "active"
					props["stage1guess"] = ""
					props["stage1displaycount"] = 0
					plr.inst.send(packetMessageRedText("The combination has been shown. Repeat it carefully."))
				}
			} else if status == "active" {
				guess, _ := props["stage1guess"].(string)
				if countVals(guess) < expected {
					props["stage1guess"] = appendValue("stage1guess", reactor.name)
				}
			}
		}
	}

	plr.inst.reactorPool.triggerHit(spawnID, 0, server, plr)

}

func (server *Server) playerUseStorage(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	const (
		storageItemDepositFee           = 100
		actionWithdraw             byte = 4
		actionDeposit                   = 5
		actionStoreMesos                = 6
		actionExit                      = 7
		storageGetSuccess               = 8
		storageGetUnknown               = 20
		storageGetNoMoney               = 13
		storageGetHavingOnlyItem        = 9
		storagePutSuccess               = 11
		storagePutIncorrectRequest      = 20
		storageSortItem                 = 8
		storagePutNoMoney               = 13
		storagePutNoSpace               = 14
		encWithdraw                     = 8
		encDeposit                      = 11
		storageDueToAnError             = 15
		storageSuccess                  = 16
	)

	accountID := conn.GetAccountID()
	if accountID == 0 {
		return
	}

	isRechargeable := func(itemID int32) bool {
		base := itemID / 10000
		return base == 207
	}

	action := reader.ReadByte()
	refreshStorage := func(op byte) {
		npcID := int32(0)
		if ctrl, ok := server.npcChat[conn]; ok && ctrl != nil {
			npcID = ctrl.npcID
		}
		plr.Send(packetNpcStorageRefresh(op, npcID, plr.storageInventory.mesos, plr.storageInventory.maxSlots, plr.storageInventory.getAllItems()))
	}
	switch action {
	case actionWithdraw:
		tab := reader.ReadByte()
		slot := reader.ReadByte()

		stIdx, it := plr.storageInventory.getBySectionSlot(tab, slot)
		if stIdx < 0 || it == nil || it.ID == 0 {
			plr.Send(packetNpcStorageResult(storageGetUnknown))
			return
		}

		out := *it
		if !out.isRechargeable() && (!out.isStackable() || out.amount <= 0) {
			out.amount = 1
		}
		out.dbID = 0
		out.slotID = 0

		if _, err := plr.GiveItem(out); err != nil {
			plr.Send(packetNpcStorageResult(storageGetHavingOnlyItem))
			return
		}

		plr.storageInventory.removeAt(byte(stIdx))
		if err := plr.storageInventory.save(plr.accountID); err != nil {
			plr.Send(packetNpcStorageResult(storageDueToAnError))
			return
		}
		refreshStorage(encWithdraw)

	case actionDeposit:
		srcSlot := reader.ReadInt16()
		itemID := reader.ReadInt32()
		amt := reader.ReadInt16()

		tab := byte(itemID / 1000000)
		itemOnChar, getErr := plr.getItem(tab, srcSlot)
		if getErr != nil || itemOnChar.ID != itemID {
			plr.Send(packetNpcStorageResult(storagePutIncorrectRequest))
			return
		}

		if !plr.storageInventory.slotsAvailable() {
			plr.Send(packetNpcStorageResult(storagePutNoSpace))
			return
		}

		if plr.mesos < storageItemDepositFee {
			plr.Send(packetNpcStorageResult(storagePutNoMoney))
			return
		}

		if isRechargeable(itemID) {
			amt = itemOnChar.amount
		} else if amt <= 0 {
			plr.Send(packetNpcStorageResult(storagePutIncorrectRequest))
			return
		} else if !itemOnChar.isStackable() {
			amt = 1
		} else if amt > itemOnChar.amount {
			amt = itemOnChar.amount
		}
		if amt < 0 {
			plr.Send(packetNpcStorageResult(storagePutIncorrectRequest))
			return
		}

		storeCopy := itemOnChar
		storeCopy.amount = amt
		storeCopy.dbID = 0
		storeCopy.slotID = 0
		storageSlot := -1
		for i := range plr.storageInventory.items {
			if plr.storageInventory.items[i].ID == 0 {
				storageSlot = i
				break
			}
		}

		if itemOnChar.isRechargeable() && amt == 0 {
			plr.removeItem(itemOnChar, false)
		} else {
			if _, remErr := plr.takeItem(itemID, srcSlot, amt, tab); remErr != nil {
				plr.Send(packetNpcStorageResult(storageDueToAnError))
				return
			}
		}

		if !plr.storageInventory.addItem(storeCopy) {
			_, _ = plr.GiveItem(storeCopy)
			plr.Send(packetNpcStorageResult(storagePutNoSpace))
			return
		}

		plr.giveMesos(-storageItemDepositFee)

		if err := plr.storageInventory.save(plr.accountID); err != nil {
			plr.giveMesos(storageItemDepositFee)
			if storageSlot >= 0 {
				plr.storageInventory.removeAt(byte(storageSlot))
			}
			_, _ = plr.GiveItem(storeCopy)
			plr.Send(packetNpcStorageResult(storageDueToAnError))
			return
		}
		refreshStorage(storagePutSuccess)

	case actionStoreMesos:
		val := reader.ReadInt32()
		if val < 0 {
			store := -val
			if store <= 0 || plr.mesos < store {
				plr.Send(packetNpcStorageResult(storagePutNoMoney))
				return
			}
			plr.giveMesos(-store)
			if err := plr.storageInventory.changeMesos(store); err != nil {
				plr.giveMesos(store)
				plr.Send(packetNpcStorageResult(storageDueToAnError))
				return
			}
			if err := plr.storageInventory.save(plr.accountID); err != nil {
				_ = plr.storageInventory.changeMesos(-store)
				plr.giveMesos(store)
				plr.Send(packetNpcStorageResult(storageDueToAnError))
				return
			}
			refreshStorage(storageSuccess)
		} else if val > 0 {
			withdraw := val
			if err := plr.storageInventory.changeMesos(-withdraw); err != nil {
				plr.Send(packetNpcStorageResult(storageGetNoMoney))
				return
			}
			plr.giveMesos(withdraw)
			if err := plr.storageInventory.save(plr.accountID); err != nil {
				_ = plr.storageInventory.changeMesos(withdraw)
				plr.giveMesos(-withdraw)
				plr.Send(packetNpcStorageResult(storageDueToAnError))
				return
			}
			refreshStorage(storageSuccess)
		} else {
			plr.Send(packetNpcStorageResult(storageDueToAnError))
		}

	case actionExit:
		return
	}
}

func (server *Server) playerHandleMessenger(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	mode := reader.ReadByte()

	switch mode {
	case constant.MessengerEnter:
		messengerID := reader.ReadInt32()
		petAcc := plr.petAccessoryItemID()
		var vis []internal.KV
		var hid []internal.KV

		base := make(map[byte]int32)
		cash := make(map[byte]int32)
		cashW := int32(0)

		for _, it := range plr.equip {
			if it.slotID >= 0 {
				continue
			}

			slot := byte(-it.slotID)
			if it.slotID < -100 {
				slot = byte(-(it.slotID + 100))
			}

			if slot == 11 {
				if it.slotID < -100 {
					cashW = it.ID
				}
				continue
			}

			if it.slotID < -100 {
				cash[slot] = it.ID
			} else {
				if _, ok := base[slot]; !ok {
					base[slot] = it.ID
				}
			}
		}

		order := func(m map[byte]int32) []byte {
			ks := make([]byte, 0, len(m))
			for k := range m {
				ks = append(ks, k)
			}
			sort.Slice(ks, func(i, j int) bool { return ks[i] < ks[j] })
			return ks
		}

		for _, k := range order(base) {
			if v, ok := cash[k]; ok {
				vis = append(vis, internal.KV{K: k, V: v})
				hid = append(hid, internal.KV{K: k, V: base[k]})
			} else {
				vis = append(vis, internal.KV{K: k, V: base[k]})
			}
		}

		for _, k := range order(cash) {
			if _, used := base[k]; !used {
				vis = append(vis, internal.KV{K: k, V: cash[k]})
			}
		}

		p := internal.PacketMessengerEnter(plr.ID, messengerID, plr.face, plr.hair, cashW, petAcc, server.id, plr.gender, plr.skin, plr.Name, vis, hid)
		server.world.Send(p)
	case constant.MessengerLeave:
		p := internal.PacketMessengerLeave(plr.ID)
		server.world.Send(p)
	case constant.MessengerInvite:
		invitee := reader.ReadString(reader.ReadInt16())
		p := internal.PacketMessengerInvite(plr.ID, server.id, plr.Name, invitee)
		server.world.Send(p)
	case constant.MessengerBlocked:
		invitee := reader.ReadString(reader.ReadInt16())
		inviter := reader.ReadString(reader.ReadInt16())
		blockMode := reader.ReadByte()
		p := internal.PacketMessengerBlocked(plr.ID, server.id, blockMode, plr.Name, invitee, inviter)
		server.world.Send(p)
	case constant.MessengerChat:
		message := reader.ReadString(reader.ReadInt16())
		p := internal.PacketMessengerChat(plr.ID, server.id, plr.Name, message)
		server.world.Send(p)
	case constant.MessengerAvatar:
		petAcc := plr.petAccessoryItemID()
		var vis []internal.KV
		var hid []internal.KV

		base := make(map[byte]int32)
		cash := make(map[byte]int32)
		cashW := int32(0)

		for _, it := range plr.equip {
			if it.slotID >= 0 {
				continue
			}

			slot := byte(-it.slotID)
			if it.slotID < -100 {
				slot = byte(-(it.slotID + 100))
			}

			if slot == 11 {
				if it.slotID < -100 {
					cashW = it.ID
				}
				continue
			}

			if it.slotID < -100 {
				cash[slot] = it.ID
			} else {
				if _, ok := base[slot]; !ok {
					base[slot] = it.ID
				}
			}
		}

		order := func(m map[byte]int32) []byte {
			ks := make([]byte, 0, len(m))
			for k := range m {
				ks = append(ks, k)
			}
			sort.Slice(ks, func(i, j int) bool { return ks[i] < ks[j] })
			return ks
		}

		for _, k := range order(base) {
			if v, ok := cash[k]; ok {
				vis = append(vis, internal.KV{K: k, V: v})
				hid = append(hid, internal.KV{K: k, V: base[k]})
			} else {
				vis = append(vis, internal.KV{K: k, V: base[k]})
			}
		}

		for _, k := range order(cash) {
			if _, used := base[k]; !used {
				vis = append(vis, internal.KV{K: k, V: cash[k]})
			}
		}

		p := internal.PacketMessengerAvatar(plr.gender, plr.skin, server.id, plr.ID, plr.face, plr.hair, cashW, petAcc, plr.Name, vis, hid)
		server.world.Send(p)
	default:
		return
	}

}

func (server *Server) playerPetSpawn(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	_ = reader.ReadInt32() // updateTime?
	slot := reader.ReadInt16()

	petIndex := -1
	for i := range plr.cash {
		if plr.cash[i].slotID == slot {
			petIndex = i
			break
		}
	}
	if petIndex < 0 {
		plr.Send(packetPlayerNoChange())
		return
	}

	petItem := &plr.cash[petIndex]
	if !petItem.pet {
		plr.Send(packetPlayerNoChange())
		return
	}

	if petItem.petData == nil {
		sn, _ := nx.GetCommoditySNByItemID(petItem.ID)
		petItem.petData = newPet(petItem.ID, sn, petItem.dbID, petItem.cashID)
		savePet(petItem)
	}
	petItem.petData.lockerSN = petItem.cashID

	petEquipped := plr.petCashID != 0
	changePet := petEquipped && plr.petCashID == petItem.petData.lockerSN

	if petEquipped {
		if plr.inst != nil {
			plr.inst.send(packetPetRemove(plr.ID, constant.PetRemoveNone))
		}
		if plr.pet != nil {
			plr.pet.spawned = false
			plr.pet.spawnDate = 0
		}
		plr.petCashID = 0
	}

	if !changePet {
		plr.petCashID = petItem.petData.lockerSN

		if plr.pet == nil || plr.pet.sn != petItem.petData.sn {
			plr.pet = petItem.petData
		}

		if shouldAutoEvolvePetOnSummon(petItem.ID) {
			plr.pet = petItem.petData
			plr.petCashID = petItem.petData.lockerSN
			plr.pet.pos = plr.pos
			if plr.RequestPetEvol() == petEvolResultSuccess {
				plr.Send(packetPetKeyMappedInit(plr.petConsumeItemID, plr.petConsumeMPItemID))
				plr.MarkDirty(DirtyPet, time.Millisecond*300)
				plr.Send(packetPlayerNoChange())
				return
			}
		}

		plr.pet.pos = plr.pos
		if plr.inst != nil {
			plr.inst.send(packetPetSpawn(plr.ID, plr.pet, plr.petAccessoryItemID()))
		}

		plr.Send(packetPlayerPetUpdate(plr.pet.lockerSN))
		plr.Send(packetPetKeyMappedInit(plr.petConsumeItemID, plr.petConsumeMPItemID))
		plr.pet.spawnDate = time.Now().Unix()
		plr.pet.spawned = true
	}

	plr.MarkDirty(DirtyPet, time.Millisecond*300)
	plr.Send(packetPlayerNoChange())
}

func (server *Server) playerPetMove(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	moveData, finalData, _, _, valid := parseMovement(reader)

	moveBytes := generateMovementBytes(moveData)

	plr.pet.updateMovement(finalData)

	field, ok := server.fields[plr.mapID]

	if !ok {
		return
	}

	inst, err := field.getInstance(plr.inst.id)

	if err != nil {
		return
	}

	inst.movePlayerPet(plr.ID, moveBytes, plr)
	if !valid {
		log.Println("unknown playerPetMove data")
		inst.sendExcept(packetPlayerNoChange(), conn)
	}
}

func (server *Server) playerPetAction(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	actType := reader.ReadByte()
	act := reader.ReadByte()
	msg := reader.ReadRestAsString()

	plr.inst.send(packetPetAction(plr.ID, actType, act, msg))
}

func (server *Server) playerPetInteraction(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	if plr.pet == nil || !plr.pet.spawned {
		return
	}

	doMultiplier := reader.ReadByte()
	interactionID := reader.ReadByte()

	petItem := plr.pet
	success := handlePetInteraction(plr, petItem, interactionID, doMultiplier == 1)
	plr.inst.send(packetPetInteraction(plr.ID, interactionID, success, false))
}

func (server *Server) playerPetLoot(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil || plr.pet == nil || !plr.pet.spawned {
		return
	}

	_ = reader.ReadByte()
	_ = reader.ReadInt32() // leading tick/unknown int
	px := reader.ReadInt16()
	py := reader.ReadInt16()
	dropID := reader.ReadInt32()
	_ = reader.ReadByte()
	_ = reader.ReadByte()
	_ = reader.ReadByte()

	err, drop := plr.inst.dropPool.findDropFromID(dropID)
	if err != nil {
		// Pet spams pickup so just silently return :)
		return
	}

	if px-drop.finalPos.x > 800 || py-drop.finalPos.y > 600 {
		// Hax
		log.Printf("Player: %s pet tried to pickup an item from far away", plr.Name)
		plr.Send(packetDropNotAvailable())
		plr.Send(packetInventoryDontTake())
		return
	}

	if !plr.petCanTakeDrop(drop) {
		return
	}

	if drop.mesos > 0 {
		amount := drop.mesos
		if !drop.byPlayer {
			amount = int32(plr.inst.dropPool.rates.mesos * float32(drop.mesos))
		}
		plr.giveMesos(amount)
	} else {
		_, err = plr.GiveItem(drop.item)
		if err != nil {
			plr.Send(packetInventoryFull())
			plr.Send(packetInventoryDontTake())
			return
		}

	}

	plr.inst.dropPool.playerAttemptPickup(drop, plr, 5)
}

func (server *Server) playerPetAutoPot(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	_ = reader.ReadByte()
	_ = reader.ReadInt32()
	slot := reader.ReadInt16()
	itemID := reader.ReadInt32()

	if err := plr.usePetAutoPotion(slot, itemID); err != nil {
		log.Printf("playerPetAutoPot rejected: player=%s slot=%d itemID=%d err=%v", plr.Name, slot, itemID, err)
		plr.noChange()
	}
}

func (server *Server) playerQuickslotKeyMappedModified(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}

	updateType := reader.ReadInt32()
	switch updateType {
	case 0: // key modified
		count := reader.ReadInt32()
		for i := int32(0); i < count; i++ {
			index := reader.ReadInt32()
			mappedType := reader.ReadByte()
			action := reader.ReadInt32()
			if index < 0 || index >= int32(len(plr.funcKeyMap.Entries)) {
				continue
			}
			plr.funcKeyMap.Entries[index] = constant.FuncKeyMapped{Type: mappedType, Action: action}
			plr.funcKeyMap.Loaded = true
			saveFuncKeyMapEntry(plr.ID, index, plr.funcKeyMap.Entries[index])
		}
	case 1: // pet consume HP item modified
		hpItemID := reader.ReadInt32()
		mpItemID := reader.ReadInt32()
		if shouldIgnorePetConsumeInitClear(plr, hpItemID, mpItemID) {
			break
		}
		plr.petConsumeItemID = hpItemID
		plr.petConsumeMPItemID = mpItemID
		savePetConsumeSettings(plr.ID, plr.petConsumeItemID, plr.petConsumeMPItemID)

	default:
		for len(reader.GetRestAsBytes()) > 0 {
			_ = reader.ReadByte()
		}
	}
}

func shouldIgnorePetConsumeInitClear(plr *Player, hpItemID, mpItemID int32) bool {
	if plr == nil {
		return false
	}
	prevHP := plr.petConsumeItemID
	prevMP := plr.petConsumeMPItemID
	if prevHP == 0 && prevMP == 0 {
		return false
	}

	clearsHP := prevHP != 0 && hpItemID == 0
	clearsMP := prevMP != 0 && mpItemID == 0
	if !clearsHP && !clearsMP {
		return false
	}

	if plr.pet == nil || !plr.pet.spawned {
		return true
	}

	if time.Since(plr.petConsumeLoadedAt) > 10*time.Second {
		return false
	}

	return true
}

func (server *Server) playerPing(conn mnet.Client, reader mpacket.Reader) {
	plr, err := server.players.GetFromConn(conn)
	if err != nil {
		return
	}
	plr.Send(packetPlayerNoChange())
}
