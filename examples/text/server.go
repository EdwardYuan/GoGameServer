package text

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"GoGameServer/src/codec"
	"GoGameServer/src/config"
	"GoGameServer/src/lib"
	"GoGameServer/src/pb"
	"GoGameServer/src/service_common"
	"google.golang.org/protobuf/proto"
)

type Server struct {
	*service_common.ServerCommon
	link         *service_common.ProxyLink
	registration *service_common.Registration
	admission    sync.Mutex
	stop         sync.Once
	workers      sync.WaitGroup
	queue        chan job
}

const Service = "text"
const NormalizeOperation = "text.normalize"

type job struct {
	request *pb.ProtoInternal
	send    func([]byte) error
	queued  time.Time
}

func NewServer(name string, id int) *Server {
	s := &Server{ServerCommon: service_common.NewServerCommon(name, id), queue: make(chan job, 64)}
	s.link = service_common.NewProxyLink(name, s.receive)
	return s
}

func (s *Server) Start() error {
	info := service_common.NewServerInfo(int32(s.Id), s.Name, Service, "", 0)
	info.Business = true
	if raw := os.Getenv("GGS_TEXT_WEIGHT"); raw != "" {
		weight, err := strconv.Atoi(raw)
		if err != nil || weight < 1 || weight > 100 {
			return errors.New("GGS_TEXT_WEIGHT 必须在 1 到 100 之间")
		}
		info.Weight = weight
	}
	if err := s.ServerCommon.Start(); err != nil {
		return err
	}
	if err := codec.SetDefaultCodecScheme(codec.CodecSchemeProtobuf); err != nil {
		return err
	}
	s.workers.Go(s.Run)
	if err := s.link.Start(config.ProxyAddr); err != nil {
		s.Stop()
		return err
	}
	var err error
	s.registration, err = service_common.RegisterService(config.EtcdUrl, info)
	if err != nil {
		s.Stop()
	}
	return err
}

func (s *Server) Stop() {
	s.stop.Do(func() {
		s.admission.Lock()
		s.ServerCommon.Stop()
		close(s.queue)
		s.admission.Unlock()
		s.registration.Stop()
		s.workers.Wait()
		s.link.FlushAndStop()
	})
}

func (s *Server) Ready() bool {
	return !s.Draining() && s.registration.Current() && s.link.Ready()
}

func (s *Server) QueueDepth() int { return len(s.queue) }

func (s *Server) receive(msg *pb.ProtoInternal, send func([]byte) error) {
	if msg.Cmd != pb.InternalBusinessRequest || msg.Operation != NormalizeOperation ||
		msg.Dst != s.Name || msg.RequestId == 0 || !strings.HasPrefix(msg.Src, "game_") {
		return
	}
	j := job{msg, send, time.Now()}
	s.admission.Lock()
	status := pb.RouteStatus_ROUTE_OVERLOADED
	switch {
	case s.Draining():
		status = pb.RouteStatus_ROUTE_UNAVAILABLE
	case msg.AdmissionExpired():
		status = pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED
	default:
		select {
		case s.queue <- j:
			s.admission.Unlock()
			return
		default:
		}
	}
	s.admission.Unlock()
	s.reply(j, status, nil)
}

func (s *Server) Run() {
	for j := range s.queue {
		if j.request.AdmissionExpired() {
			s.reply(j, pb.RouteStatus_ROUTE_DEADLINE_EXCEEDED, nil)
			continue
		}
		var request TextNormalizeRequest
		response := &TextNormalizeResponse{}
		switch {
		case len(j.request.Data) > 4096 || proto.Unmarshal(j.request.Data, &request) != nil:
			response.Rejection = "invalid_text"
		default:
			response.Text = strings.Join(strings.Fields(request.Text), " ")
			if response.Text == "" || utf8.RuneCountInString(response.Text) > 256 {
				response.Text, response.Rejection = "", "invalid_text"
			}
		}
		s.reply(j, pb.RouteStatus_ROUTE_OK, response)
	}
}

func (s *Server) reply(j job, status pb.RouteStatus, response *TextNormalizeResponse) {
	msg := pb.RouteFailure(j.request, status)
	msg.Cmd = pb.InternalBusinessResponse
	outcome := service_common.RouteOutcome(status)
	var err error
	if response != nil {
		msg.Data, err = proto.Marshal(response)
		if response.Rejection != "" {
			outcome = "rejected"
		}
	}
	if err == nil {
		var packet []byte
		packet, err = codec.EncodeMessage(msg)
		if err == nil {
			err = j.send(packet)
		}
	}
	if err != nil {
		outcome = "send_error"
	}
	s.Observe(j.request, "text_normalize", outcome, j.queued)
	lib.LogIfError(err, "Text 发送规范化结果失败")
}
