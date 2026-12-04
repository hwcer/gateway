package gateway

import (
	"errors"
	"net"
	"strings"
	"time"

	"github.com/hwcer/cosgo/values"
	"github.com/hwcer/cosrpc/redis"
	"github.com/hwcer/gateway/gwcfg"
	"github.com/hwcer/gateway/players"

	"github.com/hwcer/cosgo"
	"github.com/hwcer/cosgo/scc"
	"github.com/hwcer/cosgo/session"
	"github.com/hwcer/cosnet"
	"github.com/hwcer/coswss"
	"github.com/hwcer/logger"
	"github.com/soheilhy/cmux"
)

var mod = &Module{}

var TCP = NewTCPServer()
var HTTP = NewHttpServer()

func New() *Module {
	return mod
}

type Module struct {
	mux      cmux.CMux
	disabled bool //地址未配置：本进程不启用网关（Init/Start/Close 全旁路）
}

func (this *Module) Id() string {
	return gwcfg.ServiceTypeGate
}

// Disabled 网关是否被旁路（[gate].address 为空）。
// 供业务层判断"本进程有没有对外网关"——如 server.exe 复用为纯游戏服进程时，
// 不注册 gate 服务发现元数据、跳过网关侧回调逻辑。
func (this *Module) Disabled() bool {
	return this.disabled
}

func (this *Module) Init() (err error) {
	if err = this.Reload(); err != nil {
		return
	}
	if gwcfg.Options.Gate.Address == "" {
		//不报错：地址为空 = 本进程不启用网关（多区共享网关部署下 game 机的
		//server.exe 不再监听客户端）。路由随包 init 注册、摘不掉，宣告抑制
		//（Metadata.Del）由业务层在模块 Init 里做——框架不知道业务注册时机。
		this.disabled = true
		logger.Trace("网关未启用：[gate].address 为空")
		return nil
	}
	//🔴 必须先于 TCP.init/HTTP.init：两者按 cosrpc.Service 注册 /<service>/* 代理派发
	//路由（cosnet + HTTP 两层），而这个 map 由 redis.Start() 装填（[service] 配置解码）。
	//cosgo 的时序是全部模块先 Init、再统一 Start——放在 Start() 里就晚了：独立网关进程
	//（gate 独立编译形态）没有别的模块先填它，oauth/心跳（静态注册）照常、**其余业务消息
	//在派发层被静默丢弃**——不回确认包也不报错，表现为客户端登录后业务请求全部无响应。
	//嵌入网关的合体进程里通常有别的模块 Init 先跑过 options.Initialize 填了表，
	//该缺陷只在独立网关形态暴露。
	//redis.Start 幂等（CAS），与其它模块 Init 里的调用重复无害；Start() 里原有的
	//调用保留作兜底。
	if err = redis.Start(); err != nil {
		return
	}
	session.Heartbeat.Start()
	//session
	if gwcfg.Options.Gate.Redis != "" {
		session.Options.Storage, err = session.NewRedis(gwcfg.Options.Gate.Redis)
	} else {
		session.Options.Storage = session.NewMemory(gwcfg.Options.Gate.Capacity)
	}
	if err != nil {
		return err
	}

	if i := strings.Index(gwcfg.Options.Gate.Address, ":"); i < 0 {
		return errors.New("网关地址配置错误,格式: ip:port")
	} else if gwcfg.Options.Gate.Address[0:i] == "" {
		gwcfg.Options.Gate.Address = "0.0.0.0" + gwcfg.Options.Gate.Address
	}
	p := gwcfg.Options.Gate.Protocol
	if p.Has(gwcfg.ProtocolTypeTCP) || p.Has(gwcfg.ProtocolTypeWSS) {
		if err = TCP.init(); err != nil {
			return err
		}
	}
	if p.Has(gwcfg.ProtocolTypeHTTP) {
		if err = HTTP.init(); err != nil {
			return err
		}
	}
	//将 G2SOAuth 设置为 必须登录
	if Setting.G2SOAuth != "" {
		var ServicePath, ServiceMethod string
		if ServicePath, ServiceMethod, err = Setting.Handler.Router(Setting.G2SOAuth, values.Metadata{}); err != nil {
			return err
		}
		gwcfg.Authorize.Set(ServicePath, ServiceMethod, gwcfg.OAuthTypeOAuth)
	}
	//心跳走默认的 Player 档(要进玩家协程才刷得到心跳戳),不必额外定级,
	//但转发路径要在这里算死并校验,见 initHeartbeat
	initHeartbeat()

	return nil
}

func (this *Module) Start() (err error) {
	if this.disabled {
		return nil
	}
	if err = redis.Start(); err != nil {
		return
	}
	//掉线会话清理器:TCP 掉线只解绑 socket 不产生 Release,Redis 后端下表项与
	//频道成员会永久滞留——定期清扫是双后端行为对齐的最后一块
	players.StartSweeper()
	if gwcfg.Options.Gate.Protocol.CMux() {
		var ln net.Listener
		if ln, err = net.Listen("tcp", gwcfg.Options.Gate.Address); err != nil {
			return err
		}
		this.mux = cmux.New(ln)
	}
	p := gwcfg.Options.Gate.Protocol
	//SOCKET
	if p.Has(gwcfg.ProtocolTypeTCP) {
		if this.mux != nil {
			so := this.mux.Match(cosnet.Matcher)
			err = TCP.Accept(so)
		} else {
			err = TCP.Listen(gwcfg.Options.Gate.Address)
		}
		if err != nil {
			return err
		}
	}
	//http
	if p.Has(gwcfg.ProtocolTypeHTTP) {
		if this.mux != nil {
			so := this.mux.Match(cmux.HTTP1Fast())
			err = HTTP.Accept(so)
		} else {
			err = HTTP.Listen(gwcfg.Options.Gate.Address)
		}
		if err != nil {
			return err
		}
	}

	// websocket
	if p.Has(gwcfg.ProtocolTypeWSS) {
		if p.Has(gwcfg.ProtocolTypeHTTP) {
			err = HTTP.wss() //在COSWEB上启动WS,与HTTP共用监听器
		} else if this.mux != nil {
			// cmux 已占用端口,WSS 必须走 mux 的 HTTP 匹配器,不能再自行绑定端口
			so := this.mux.Match(cmux.HTTP1Fast())
			err = coswss.Accept(TCP.Sockets, so, gwcfg.Options.Gate.Websocket)
		} else {
			// 独占端口:使用coswss.New创建WebSocket服务器
			err = coswss.New(TCP.Sockets, gwcfg.Options.Gate.Address, gwcfg.Options.Gate.Websocket)
		}
		if err != nil {
			return err
		}
	}

	if this.mux != nil {
		err = scc.Timeout(time.Second, func() error { return this.mux.Serve() })
		if errors.Is(err, scc.ErrorTimeout) {
			err = nil
		}
	}
	return err
}

func (this *Module) Reload() error {

	if err := cosgo.Config.Unmarshal(&gwcfg.Options); err != nil {
		return err
	}
	if gwcfg.Options.Appid == "" {
		gwcfg.Options.Appid = cosgo.Name()
	}

	return nil
}
func (this *Module) Close() (err error) {
	if this.mux != nil {
		this.mux.Close()
	}
	return nil
}
