package channel

import (
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"time"

	"github.com/Hucaru/Valhalla/common/opcode"
	"github.com/Hucaru/Valhalla/constant"
	"github.com/Hucaru/Valhalla/constant/skill"
	"github.com/Hucaru/Valhalla/mpacket"
	"github.com/Hucaru/Valhalla/nx"
)

type monster struct {
	controller, summoner   *Player
	id                     int32
	spawnID                int32
	pos                    pos
	homeFoothold           int16
	faceLeft               bool
	hp, mp                 int32
	maxHP, maxMP           int32
	hpRecovery, mpRecovery int32
	level                  int32
	exp                    int32
	maDamage               int32
	mdDamage               int32
	paDamage               int32
	pdDamage               int32
	summonType             int8 // -2: fade in spawn animation, -1: no spawn animation, 0: balrog summon effect?
	summonOption           int32
	boss                   bool
	undead                 bool
	elemAttr               int32
	invincible             bool
	firstAttack            bool
	selfDestruction        int32
	damagedByMob           bool
	speed                  int32
	eva                    int32
	acc                    int32
	link                   int32
	flySpeed               int32
	noRegen                int32
	fixedDamage            int32
	skills                 map[byte]byte
	attacks                []nx.MobAttackInfo
	revives                []int32
	stance                 byte
	poison                 bool

	lastAttackTime int64
	lastSkillTime  int64
	lastSkillUseMS int64
	skillTimes     map[byte]int64

	skillID             byte
	skillLevel          byte
	statBuff            int32
	calcDamageStatIndex byte

	buffs            map[int32]*mobBuff
	buffExpireTimers map[int32]*time.Timer

	dmgTaken map[*Player]int32

	dropsItems bool
	dropsMesos bool

	hpBgColour byte
	hpFgColour byte

	spawnInterval int64
	timeToSpawn   time.Time

	lastStatusUpdate int64
	lastHeal         int64
	lastTimeAttacked int64
	lastPoisonTick   int64

	// Controller packets are ordered by moveID on the client. Keep the latest
	// accepted move serial so delayed packets from an old control epoch can no
	// longer mutate server state after a handoff.
	controllerGeneration uint32
	lastCtrlMoveID       int16
	lastCtrlMoveIDValid  bool
	lastCtrlMoveAtMS     int64
	lastControllerChange int64
	lastControllerSyncMS int64
	nextAttackPossible   bool
	ctrlPriority         int32
}

func isVisibleMobSelfBuffStat(statMask int32) bool {
	switch statMask {
	case skill.MobStat.PowerUp,
		skill.MobStat.MagicUp,
		skill.MobStat.PowerGuardUp,
		skill.MobStat.MagicGuardUp,
		skill.MobStat.PhysicalImmune,
		skill.MobStat.MagicImmune:
		return true
	default:
		return false
	}
}

const mobCalcDamageStatMask int32 = 0x2ADF01F

func isCalcDamageMobStat(statMask int32) bool {
	return (statMask & mobCalcDamageStatMask) != 0
}

func (m *monster) advanceCalcDamageStatIndex(statMask int32) byte {
	if !isCalcDamageMobStat(statMask) {
		return m.calcDamageStatIndex
	}
	if m.calcDamageStatIndex >= 127 {
		m.calcDamageStatIndex = 0
	}
	m.calcDamageStatIndex++
	return m.calcDamageStatIndex
}

func (m *monster) hasVisibleSelfBuff() bool {
	if m == nil || len(m.buffs) == 0 {
		return false
	}
	for _, statMask := range []int32{
		skill.MobStat.PowerUp,
		skill.MobStat.MagicUp,
		skill.MobStat.PowerGuardUp,
		skill.MobStat.MagicGuardUp,
		skill.MobStat.PhysicalImmune,
		skill.MobStat.MagicImmune,
	} {
		if (m.statBuff & statMask) == 0 {
			continue
		}
		if buff, ok := m.buffs[statMask]; ok && buff != nil && buff.visible {
			return true
		}
	}
	return false
}

func (m *monster) refreshVisibleSelfBuffSync(inst *fieldInstance) {
	if inst == nil || len(m.buffs) == 0 {
		return
	}

	now := time.Now().UnixMilli()
	if m.lastStatusUpdate != 0 && now-m.lastStatusUpdate < 2000 {
		return
	}

	for statMask, buff := range m.buffs {
		if buff == nil || !buff.visible || !isVisibleMobSelfBuffStat(statMask) {
			continue
		}
		remainingMS := buff.expiresAt - now
		if remainingMS <= 0 {
			continue
		}
		remainingSec := int16((remainingMS + 999) / 1000)
		if remainingSec < 1 {
			remainingSec = 1
		}
		inst.send(packetMobStatSet(m.spawnID, statMask, buff.value, buff.skillID, remainingSec, 0, m.advanceCalcDamageStatIndex(statMask)))
	}

	m.lastStatusUpdate = now
}

var mobStatusEncodeOrder = []int32{
	0x1,
	0x2,
	0x4,
	0x8,
	0x10,
	0x20,
	0x40,
	0x80,
	0x100,
	0x200,
	0x400,
	0x800,
	0x1000,
	0x2000,
	0x4000,
	0x8000,
	0x40000,
	0x80000,
	0x10000,
	0x20000,
	0x200000,
	0x400000,
	0x1000000,
	0x2000000,
}

func createMonsterFromData(spawnID int32, life nx.Life, m nx.Mob, dropsItems, dropsMesos bool) monster {
	faceLeft := life.FaceLeft
	stance := initialMobMoveAction(faceLeft, int32(m.Speed), int32(m.FlySpeed))
	homeFoothold := life.Foothold
	if m.FlySpeed != 0 {
		homeFoothold = 0
	}

	return monster{
		id:               life.ID,
		spawnID:          spawnID,
		pos:              newPos(life.X, life.Y, life.Foothold),
		homeFoothold:     homeFoothold,
		faceLeft:         faceLeft,
		hp:               m.HP,
		mp:               m.MP,
		maxHP:            m.MaxHP,
		maxMP:            m.MaxMP,
		exp:              int32(m.Exp),
		level:            int32(m.Level),
		maDamage:         int32(m.MADamage),
		mdDamage:         int32(m.MDDamage),
		paDamage:         int32(m.PADamage),
		pdDamage:         int32(m.PDDamage),
		undead:           m.Undead > 0,
		elemAttr:         0,
		invincible:       m.Invincible > 0,
		firstAttack:      m.FirstAttack > 0,
		selfDestruction:  int32(m.SelfDestruction),
		damagedByMob:     m.DamagedByMob > 0,
		speed:            int32(m.Speed),
		eva:              int32(m.Eva),
		acc:              int32(m.Acc),
		link:             int32(m.Link),
		flySpeed:         int32(m.FlySpeed),
		noRegen:          int32(m.NoRegen),
		fixedDamage:      int32(m.FixedDamage),
		revives:          m.Revives,
		attacks:          m.Attacks,
		stance:           stance,
		summonType:       constant.MobSummonTypeRegen,
		boss:             m.Boss > 0,
		hpBgColour:       byte(m.HPTagBGColor),
		hpFgColour:       byte(m.HPTagColor),
		spawnInterval:    life.MobTime,
		dmgTaken:         make(map[*Player]int32),
		skills:           nx.GetMobSkills(life.ID),
		skillTimes:       make(map[byte]int64),
		buffs:            make(map[int32]*mobBuff),
		buffExpireTimers: make(map[int32]*time.Timer),
		poison:           false,
		lastHeal:         time.Now().Unix(),
		lastSkillTime:    0,
		ctrlPriority:     1000,
	}
}

func initialMobMoveAction(faceLeft bool, speed, flySpeed int32) byte {
	action := byte(2)
	if flySpeed != 0 {
		action = 12
	} else if speed == 0 {
		action = 4
	}
	if faceLeft {
		action |= 1
	}
	return action
}

func createMonsterFromID(spawnID, id int32, p pos, controller *Player, dropsItems, dropsMesos bool, summoner int32) (monster, error) {
	m, err := nx.GetMob(id)
	if err != nil {
		return monster{}, fmt.Errorf("Unknown mob ID: %v", id)
	}

	// If this isn't working with regards to position make the foothold equal to Player? nearest to pos?
	mob := createMonsterFromData(spawnID, nx.Life{ID: id, Foothold: p.foothold, X: p.x, Y: p.y, FaceLeft: true}, m, dropsItems, dropsMesos)
	mob.summoner = controller

	return mob, nil
}

func (m *monster) setController(controller *Player, follow bool) {
	if controller == nil {
		return
	}
	if m.controller == controller {
		return
	}
	if m.controller != nil {
		m.controller.Send(packetMobEndControl(*m))
	}
	m.controller = controller
	m.controllerGeneration++
	nowMS := time.Now().UnixMilli()
	m.lastControllerChange = nowMS
	m.lastControllerSyncMS = nowMS
	m.lastCtrlMoveIDValid = false
	m.lastCtrlMoveAtMS = 0
	controller.Send(packetMobControl(*m, follow))
}

func (m *monster) removeController() {
	if m.controller != nil {
		m.controller.Send(packetMobEndControl(*m))
		m.controller = nil
		m.controllerGeneration++
		nowMS := time.Now().UnixMilli()
		m.lastControllerChange = nowMS
		m.lastControllerSyncMS = nowMS
		m.lastCtrlMoveIDValid = false
		m.lastCtrlMoveAtMS = 0
	}
}

func (m *monster) refreshController(follow bool) {
	if m.controller == nil {
		return
	}
	m.lastControllerSyncMS = time.Now().UnixMilli()
	m.controller.Send(packetMobControl(*m, follow))
}

func isNewerMobCtrlMoveID(prev, next int16) bool {
	return int16(next-prev) > 0
}

func (m *monster) acceptsCtrlMove(moveID int16) bool {
	if !m.lastCtrlMoveIDValid {
		return true
	}
	return isNewerMobCtrlMoveID(m.lastCtrlMoveID, moveID)
}

func (m *monster) noteAcceptedCtrlMove(moveID int16) {
	m.lastCtrlMoveID = moveID
	m.lastCtrlMoveIDValid = true
	m.lastCtrlMoveAtMS = time.Now().UnixMilli()
}

func (m *monster) acknowledgeController(moveID int16, movData movementFrag, allowedToUseSkill bool, skill, level byte) {
	if movData.posSet {
		m.pos.x = movData.x
		m.pos.y = movData.y
		m.pos.foothold = movData.foothold
	}
	m.stance = movData.stance
	m.faceLeft = m.stance%2 == 1

	if m.controller == nil {
		return
	}

	// Clamp MP to int16 range to avoid overflow
	mp16 := int16(math.MaxInt16)
	if m.mp < int32(math.MaxInt16) {
		mp16 = int16(m.mp)
	}
	m.controller.Send(packetMobControlAcknowledge(m.spawnID, moveID, allowedToUseSkill, mp16, skill, level))
}

func (m monster) hasHPBar() (bool, int32, int32, int32, byte, byte) {
	return (m.boss && m.hpBgColour > 0), m.id, m.hp, m.maxHP, m.hpFgColour, m.hpBgColour
}

func (m *monster) getMobSkill(delay int16, skillLevel, skillID byte) (byte, byte, nx.MobSkill) {
	// If sealed, cannot use skills
	if (m.statBuff & skill.MobStat.SealSkill) > 0 {
		return 0, 0, nx.MobSkill{}
	}

	levels, err := nx.GetMobSkill(skillID)
	if err != nil {
		m.skillID = 0
		return 0, 0, nx.MobSkill{}
	}

	if skillLevel == 0 || int(skillLevel) > len(levels) {
		return 0, 0, nx.MobSkill{}
	}
	skillData := levels[skillLevel-1]

	m.mp -= skillData.MpCon
	if m.mp < 0 {
		m.mp = 0
	}

	return skillID, skillLevel, skillData
}

func (m *monster) giveDamage(damager *Player, dmg ...int32) {
	for _, v := range dmg {
		if v > m.hp {
			v = m.hp
		}
		m.hp -= v

		if damager != nil {
			m.dmgTaken[damager] += v
		}
	}
	// Always update lastTimeAttacked
	m.lastTimeAttacked = time.Now().Unix()
}

func (m *monster) stealMP(rng *rand.Rand, prop, percent int32) int32 {
	if m == nil || rng == nil || m.boss || percent <= 0 {
		return 0
	}

	drain := (percent * m.maxMP) / 100
	if drain > m.mp {
		drain = m.mp
	}

	if rng.Intn(100) >= int(prop) || drain < 0 {
		drain = 0
	}

	m.mp -= drain
	return drain
}

func (m monster) displayBytes() []byte {
	p := mpacket.NewPacket()

	p.WriteInt32(m.spawnID)
	p.WriteByte(m.calcDamageStatIndex)
	p.WriteInt32(m.id)

	p.WriteUint32(uint32(m.statBuff))

	nowMs := time.Now().UnixMilli()
	for _, singleBitMask := range mobStatusEncodeOrder {
		if (m.statBuff & singleBitMask) != 0 {
			var (
				value         int16
				sourceSkillID int32
				durationUnits int16
			)

			buff, ok := m.buffs[singleBitMask]
			if !ok {
				for mask, b := range m.buffs {
					if (mask & singleBitMask) != 0 {
						buff = b
						ok = true
						break
					}
				}
			}

			if ok && buff != nil {
				value = buff.value
				sourceSkillID = buff.skillID

				if buff.expiresAt > 0 {
					remainMs := buff.expiresAt - nowMs
					if remainMs < 0 {
						remainMs = 0
					}
					durationUnits = int16(remainMs / 500)
				} else {
					durationUnits = buff.duration * 2
				}
			} else {
				value = 0
				sourceSkillID = 0
				durationUnits = 0
			}

			p.WriteInt16(value)
			p.WriteInt32(sourceSkillID)
			p.WriteInt16(durationUnits)
		}
	}

	p.WriteInt16(m.pos.x)
	p.WriteInt16(m.pos.y)

	p.WriteByte(m.stance)        // BMS/client expect the raw move-action byte here, not a synthesized flag field.
	p.WriteInt16(m.pos.foothold) // current foothold
	p.WriteInt16(m.homeFoothold) // BMS home foothold (0 for flying mobs)
	p.WriteInt8(m.summonType)

	if m.summonType == constant.MobSummonTypeRevive || m.summonType >= 0 {
		p.WriteInt32(m.summonOption) // when -3 used to link mob to a death using spawnID
	}

	p.WriteByte(0xFF)

	return p
}

func (m monster) String() string {
	sid := strconv.Itoa(int(m.spawnID))
	mid := strconv.Itoa(int(m.id))

	hp := strconv.Itoa(int(m.hp))
	mhp := strconv.Itoa(int(m.maxHP))

	mp := strconv.Itoa(int(m.mp))
	mmp := strconv.Itoa(int(m.maxMP))

	return sid + "(" + mid + ") " + hp + "/" + mhp + " " + mp + "/" + mmp + " (" + m.pos.String() + ")"
}

func (m *monster) update(inst *fieldInstance, t time.Time) {
	checkTime := t.Unix()
	m.lastStatusUpdate = checkTime

	if m.hp <= 0 {
		return
	}

	if (m.statBuff&skill.MobStat.Poison) != 0 && m.buffs != nil {
		if buff, ok := m.buffs[skill.MobStat.Poison]; ok && buff != nil {
			if checkTime-m.lastPoisonTick >= 1 {
				m.lastPoisonTick = checkTime

				dmg := int32(buff.value)
				if dmg < 1 {
					dmg = 1
				}

				if m.hp <= 1 {
					m.removeDebuff(skill.MobStat.Poison, inst)
					return
				}
				if dmg >= m.hp {
					dmg = m.hp - 1
				}

				if inst != nil {
					var owner *Player
					for _, p := range inst.players {
						if p != nil && p.ID == buff.ownerID {
							owner = p
							break
						}
					}

					if owner != nil {
						if m.dmgTaken == nil {
							m.dmgTaken = make(map[*Player]int32)
						}
						m.dmgTaken[owner] += dmg
					}

					inst.lifePool.mobDamaged(m.spawnID, nil, dmg)

					if m.hp <= 1 {
						m.removeDebuff(skill.MobStat.Poison, inst)
					}
				}
			}
		}
	}

	if (checkTime - m.lastHeal) > 30 {
		regenhp, regenmp := m.calculateHeal()
		m.healMob(regenhp, regenmp)
		m.lastHeal = checkTime
	}
}

func (mob *monster) chooseNextSkill() (byte, byte) {
	var chosenID, chosenLevel byte
	if (mob.statBuff&skill.MobStat.SealSkill) > 0 || (time.Now().Unix()-mob.lastSkillTime) < 10 {
		return 0, 0
	}

	// While a visible mob self-buff is active, do not advertise another pending
	// skill to the controller. The controller client uses CtrlAck skill bytes as
	// current intent, which can replace the still-active self-buff indicator.
	for _, statMask := range []int32{
		skill.MobStat.PowerUp,
		skill.MobStat.MagicUp,
		skill.MobStat.PowerGuardUp,
		skill.MobStat.MagicGuardUp,
		skill.MobStat.PhysicalImmune,
		skill.MobStat.MagicImmune,
	} {
		if (mob.statBuff & statMask) == 0 {
			continue
		}
		if buff, ok := mob.buffs[statMask]; ok && buff != nil && buff.visible {
			return 0, 0
		}
	}

	if (mob.statBuff&skill.MobStat.PhysicalImmune) > 0 || (mob.statBuff&skill.MobStat.MagicImmune) > 0 {
		return 0, 0
	}

	candidates := make([]byte, 0, len(mob.skills))
	for id, lvl := range mob.skills {
		levels, err := nx.GetMobSkill(id)
		if err != nil {
			continue
		}
		if lvl == 0 || int(lvl) > len(levels) {
			continue
		}
		skillData := levels[lvl-1]

		// MP check
		if mob.mp < skillData.MpCon {
			continue
		}
		// HP threshold check. MobSkill.img 'hp' is the max HP percent at which
		// the mob is allowed to use the skill (e.g. cancels often start below 99%).
		if skillData.Hp > 0 && mob.maxHP > 0 {
			hpPercent := (mob.hp * 100) / mob.maxHP
			if hpPercent > skillData.Hp {
				continue
			}
		}
		// Cooldown check
		if last, ok := mob.skillTimes[id]; ok {
			if last+skillData.Interval > time.Now().Unix() {
				continue
			}
		}

		// Skip buffs already active
		if mob.statBuff > 0 {
			alreadySet := false
			switch id {
			case skill.Mob.WeaponAttackUp, skill.Mob.WeaponAttackUpAoe:
				alreadySet = (mob.statBuff & skill.MobStat.PowerUp) > 0
			case skill.Mob.MagicAttackUp, skill.Mob.MagicAttackUpAoe:
				alreadySet = (mob.statBuff & skill.MobStat.MagicUp) > 0
			case skill.Mob.WeaponDefenceUp, skill.Mob.WeaponDefenceUpAoe:
				alreadySet = (mob.statBuff & skill.MobStat.PowerGuardUp) > 0
			case skill.Mob.MagicDefenceUp, skill.Mob.MagicDefenceUpAoe:
				alreadySet = (mob.statBuff & skill.MobStat.MagicGuardUp) > 0
			case skill.Mob.WeaponImmunity:
				alreadySet = (mob.statBuff&skill.MobStat.PhysicalImmune) > 0 || (mob.statBuff&skill.MobStat.MagicImmune) > 0
			case skill.Mob.MagicImmunity:
				alreadySet = (mob.statBuff&skill.MobStat.PhysicalImmune) > 0 || (mob.statBuff&skill.MobStat.MagicImmune) > 0
			case skill.Mob.McSpeedUp:
				alreadySet = (mob.statBuff & skill.MobStat.Speed) > 0
			default:
			}
			if alreadySet {
				continue
			}
		}

		candidates = append(candidates, id)
	}

	if len(candidates) > 0 {
		chosenID = candidates[rand.Intn(len(candidates))]
		chosenLevel = mob.skills[chosenID]
	}

	if chosenLevel == 0 {
		chosenID = 0
	}
	return chosenID, chosenLevel
}

func (m *monster) healMob(hp, mp int32) {
	if hp > 0 && m.hp < m.maxHP {
		newHP := m.hp + hp
		if newHP > m.maxHP {
			newHP = m.maxHP
		} else if newHP < 0 {
			newHP = 0
		}
		m.hp = newHP
	}

	if mp > 0 && m.mp < m.maxMP {
		newMP := m.mp + mp
		if newMP > m.maxMP {
			newMP = m.maxMP
		} else if newMP < 0 {
			newMP = 0
		}
		m.mp = newMP
	}
}

func (m monster) calculateHeal() (hp int32, mp int32) {
	// Base regen: 1% per tick
	hp = m.maxHP / 100
	mp = m.maxMP / 100

	// Always allow MP regen (mobs need MP to attack).
	// Only allow HP regen if not recently attacked (60s grace).
	if time.Now().Unix()-m.lastTimeAttacked < 60 {
		return 0, mp
	}
	return hp, mp
}

type mobBuff struct {
	ownerID   int32
	skillID   int32
	value     int16
	duration  int16
	expiresAt int64
	visible   bool
}

// applyBuff applies a buff to the mob from a player skill
func (m *monster) applyBuff(ownerID, skillID int32, skillLevel byte, statMask int32, inst *fieldInstance) {
	if m.buffs == nil {
		m.buffs = make(map[int32]*mobBuff)
	}
	if m.buffExpireTimers == nil {
		m.buffExpireTimers = make(map[int32]*time.Timer)
	}

	skillData, err := nx.GetPlayerSkill(skillID)
	if err != nil || skillLevel == 0 || int(skillLevel) > len(skillData) {
		return
	}

	si := skillData[skillLevel-1]
	if !shouldApplyPlayerMobDebuff(si.Prop) {
		return
	}

	var value int16
	switch skill.Skill(skillID) {
	case skill.ArrowBomb:
		if m.boss {
			return
		}
		value = 1
	case skill.Threaten, skill.ArmorCrash, skill.PowerCrash, skill.MagicCrash:
		value = int16(si.X)
	case skill.Slow, skill.ILSlow:
		value = int16(si.X)
	case skill.Seal, skill.ILSeal:
		value = 1
	case skill.ShadowWeb:
		if m.boss {
			return
		}
		divisor := int32(50 - skillLevel)
		if divisor <= 0 {
			divisor = 1
		}
		value = int16(m.maxHP / divisor)
	case skill.Doom:
		if m.boss {
			return
		}
		value = 1
	case skill.PoisonMyst:
		divisor := 70 - int32(skillLevel)
		if divisor <= 0 {
			divisor = 1
		}
		poisonDamage := m.maxHP / divisor
		magicAttack := int32(si.Mad)

		if magicAttack > poisonDamage {
			value = int16(magicAttack)
		} else {
			value = int16(poisonDamage)
		}
	default:
		value = 1
	}

	if value == 0 {
		value = 1
	}

	duration := int16(si.Time)
	if duration <= 0 {
		duration = 30
	}

	expiresAt := time.Now().Add(time.Duration(duration) * time.Second).UnixMilli()

	m.buffs[statMask] = &mobBuff{
		skillID:   skillID,
		value:     value,
		duration:  duration,
		expiresAt: expiresAt,
		ownerID:   ownerID,
		visible:   true,
	}

	m.statBuff |= statMask

	if timer, ok := m.buffExpireTimers[statMask]; ok && timer != nil {
		timer.Stop()
	}

	if inst != nil && inst.dispatch != nil {
		m.buffExpireTimers[statMask] = time.AfterFunc(time.Duration(duration)*time.Second, func() {
			inst.post(func() {
				m.removeDebuff(statMask, inst)
			})
		})
	}

	inst.send(packetMobStatSet(m.spawnID, statMask, value, skillID, duration, 0, m.advanceCalcDamageStatIndex(statMask)))
}

func shouldApplyPlayerMobDebuff(prop int64) bool {
	if prop <= 0 {
		return true
	}
	return rand.Intn(100) < int(prop)
}

// removeDebuff removes a debuff from the mob
func (m *monster) removeDebuff(statMask int32, inst *fieldInstance) {
	if m.buffs == nil {
		return
	}

	buff := m.buffs[statMask]
	delete(m.buffs, statMask)

	m.statBuff &^= statMask

	if timer, ok := m.buffExpireTimers[statMask]; ok && timer != nil {
		timer.Stop()
		delete(m.buffExpireTimers, statMask)
	}

	if inst != nil && (buff == nil || buff.visible) {
		calcIndex := m.advanceCalcDamageStatIndex(statMask)
		inst.send(packetMobStatReset(m.spawnID, statMask, calcIndex))
	}
}

func (m *monster) applyTimedStat(statMask int32, value int16, skillID int32, duration int16, inst *fieldInstance, sendPacket bool) {
	if statMask == 0 || inst == nil {
		return
	}
	if value == 0 {
		value = 1
	}
	if duration <= 0 {
		duration = 30
	}
	if m.buffs == nil {
		m.buffs = make(map[int32]*mobBuff)
	}
	if m.buffExpireTimers == nil {
		m.buffExpireTimers = make(map[int32]*time.Timer)
	}

	expiresAt := time.Now().Add(time.Duration(duration) * time.Second).UnixMilli()
	m.buffs[statMask] = &mobBuff{
		skillID:   skillID,
		value:     value,
		duration:  duration,
		expiresAt: expiresAt,
		visible:   sendPacket,
	}
	m.statBuff |= statMask

	if timer, ok := m.buffExpireTimers[statMask]; ok && timer != nil {
		timer.Stop()
	}
	if inst.dispatch != nil {
		m.buffExpireTimers[statMask] = time.AfterFunc(time.Duration(duration)*time.Second, func() {
			inst.post(func() {
				m.removeDebuff(statMask, inst)
			})
		})
	}

	if sendPacket {
		calcIndex := m.advanceCalcDamageStatIndex(statMask)
		inst.send(packetMobStatSet(m.spawnID, statMask, value, skillID, duration, 0, calcIndex))
	}
}

func packetMobStatSet(spawnID int32, statMask int32, value int16, skillID int32, duration int16, delay int16, calcDamageStatIndex byte) mpacket.Packet {
	p := mpacket.CreateWithOpcode(opcode.SendChannelMobStatSet)
	p.WriteInt32(spawnID)
	p.WriteUint32(uint32(statMask))

	durationUnits := duration * 2
	for _, mask := range mobStatusEncodeOrder {
		if (statMask & mask) != 0 {
			p.WriteInt16(value)
			p.WriteInt32(skillID)
			p.WriteInt16(durationUnits)
		}
	}

	p.WriteInt16(delay)
	p.WriteByte(calcDamageStatIndex)
	return p
}

func packetMobControl(m monster, chase bool) mpacket.Packet {
	p := mpacket.CreateWithOpcode(opcode.SendChannelControlMob)
	if chase {
		p.WriteByte(0x02)
	} else {
		p.WriteByte(0x01)
	}
	p.Append(m.displayBytes())

	return p
}

func packetMobControlAcknowledge(mobID int32, moveID int16, allowedToUseSkill bool, mp int16, skill byte, level byte) mpacket.Packet {
	p := mpacket.CreateWithOpcode(opcode.SendChannelControlMobAck)
	p.WriteInt32(mobID)
	p.WriteInt16(moveID)
	p.WriteBool(allowedToUseSkill)
	p.WriteInt16(mp) // Protocol appears to expect 16-bit here; value is clamped at call site
	p.WriteByte(skill)
	p.WriteByte(level)

	return p
}

func packetMobEndControl(m monster) mpacket.Packet {
	p := mpacket.CreateWithOpcode(opcode.SendChannelControlMob)
	p.WriteByte(0)
	p.WriteInt32(m.spawnID)

	return p
}

func packetMobShowHpChange(spawnID int32, dmg int32) mpacket.Packet {
	p := mpacket.CreateWithOpcode(opcode.SendChannelMobDamage)
	p.WriteInt32(spawnID)
	p.WriteByte(0)
	p.WriteInt32(dmg)

	return p
}

func packetMobStatReset(spawnID int32, statMask int32, calcDamageStatIndex byte) mpacket.Packet {
	p := mpacket.CreateWithOpcode(opcode.SendChannelMobStatReset)
	p.WriteInt32(spawnID)
	p.WriteInt32(statMask)
	p.WriteByte(calcDamageStatIndex)

	return p
}

func packetMobSuspendReset(spawnID int32, suspendReset bool) mpacket.Packet {
	p := mpacket.CreateWithOpcode(opcode.SendChannelMobSuspendReset)
	p.WriteInt32(spawnID)
	p.WriteBool(suspendReset)
	return p
}

func packetMobAffected(spawnID int32, skillID int32, delay int16) mpacket.Packet {
	p := mpacket.CreateWithOpcode(opcode.SendChannelMobAffected)
	p.WriteInt32(spawnID)
	p.WriteInt16(delay)
	p.WriteInt32(skillID)

	return p
}
