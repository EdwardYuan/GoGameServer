package lib

import (
	"github.com/streadway/amqp"
)

// RabbitClient 保存 RabbitMQ 的连接、交换机和队列
type RabbitClient struct {
	Conn      *amqp.Connection
	Channel   *amqp.Channel
	Exchanges map[string]string
	Queues    map[string]*amqp.Queue
}

func NewRabbitClient() *RabbitClient {
	return &RabbitClient{}
}

// Start 建立 RabbitMQ 连接和通道，然后声明一个交换机和
// 一个队列。它接收四个参数：url 表示 RabbitMQ 主机，xName
// 表示交换机名称，qName 表示队列名称，xType 定义
// 交换机类型。
func (r *RabbitClient) Start(url string, xName string, qName string, xType string) error {
	var err error
	r.Conn, err = amqp.Dial(url)
	SysLoggerFatal(err, "Connect to RabbitMQ Error")

	r.Channel, err = r.Conn.Channel()
	SysLoggerFatal(err, "RabbitMQ New Channel Error")
	err = r.Channel.ExchangeDeclare(xName, xType,
		false,
		false,
		false,
		false,
		nil,
	)
	SysLoggerFatal(err, "Rabbit Declare Exchange Error")
	r.Exchanges = make(map[string]string)
	r.Exchanges[xName] = xName
	q, err := r.Channel.QueueDeclare(qName,
		false,
		false,
		false,
		false,
		nil,
	)
	SysLoggerFatal(err, "RabbitMQ Declare Queue Error")
	r.Queues = make(map[string]*amqp.Queue)
	r.Queues[qName] = &q
	return err
}

func (r *RabbitClient) Stop() {
	if r.Channel != nil {
		if err := r.Channel.Close(); err != nil {
			LogIfError(err, "Close Rabbit Client error")
		}
	}
	if r.Conn != nil {
		if err := r.Conn.Close(); err != nil {
			LogIfError(err, "Close amqp Connection error")
		}
	}
}

// NewExchange 声明一个新交换机并添加到 map 中
func (r *RabbitClient) NewExchange(xName string, kind string, durable bool,
	autoDel bool, internal bool, noWait bool, args amqp.Table) error {
	err := r.Channel.ExchangeDeclare(
		xName,
		kind,
		durable,
		autoDel,
		internal,
		noWait,
		args,
	)
	SysLoggerFatal(err, "RabbitMQ Declare exchange error")
	if err == nil {
		r.Exchanges[xName] = xName
	}
	return err
}

// NewQueue 声明一个新队列并添加到 map 中
func (r *RabbitClient) NewQueue(qName string, durable bool, autoDel bool,
	exclusive bool, noWait bool, args amqp.Table) error {
	q, err := r.Channel.QueueDeclare(
		qName,
		durable,
		autoDel,
		exclusive,
		noWait,
		args,
	)
	SysLoggerFatal(err, "RabbitMQ Declare Queue Error")
	if err == nil {
		r.Queues[qName] = &q
	}
	return err
}

// ExchangeBind 封装 amqp.ExchangeBind 方法
func (r *RabbitClient) ExchangeBind(dest string, src string, routingKey string,
	noWait bool, args amqp.Table) error {
	return r.Channel.ExchangeBind(
		dest,
		routingKey,
		src,
		noWait,
		args,
	)
}

// DefaultBind 设置 rabbit 客户端的默认绑定
func (r *RabbitClient) DefaultBind(dest string, src string, key string) error {
	return r.Channel.ExchangeBind(
		dest,
		key,
		src,
		false,
		nil,
	)
}

// QueueBind 封装 amqp.QueueBind 方法
func (r *RabbitClient) QueueBind(name string, bindingKey string, xName string,
	noWait bool, args amqp.Table) error {
	return r.Channel.QueueBind(
		name,
		bindingKey,
		xName,
		noWait,
		args,
	)
}

func (r *RabbitClient) Publish(xName string, key string, mandatory bool,
	immediate bool, contentType string, encoding string, data []byte) error {
	p := amqp.Publishing{
		ContentType:     contentType,
		ContentEncoding: encoding,
		Body:            data,
	}
	return r.Channel.Publish(xName, key, mandatory, immediate, p)
}

func (r *RabbitClient) SimplePublish(xName string, key string, data []byte) error {
	p := amqp.Publishing{
		ContentType: "plain/text",
		Body:        data,
	}
	return r.Channel.Publish(xName, key, false, false, p)
}

func (r *RabbitClient) Consume(qName string, consumer string, autoAck bool,
	exclusive bool, noLocal bool, noWait bool, args amqp.Table) (<-chan amqp.Delivery, error) {
	return r.Channel.Consume(
		qName,
		consumer,
		autoAck,
		exclusive,
		noLocal,
		noWait,
		args,
	)
}

func (r *RabbitClient) SimpleConsume(qName string, consumer string) (<-chan amqp.Delivery, error) {
	return r.Channel.Consume(
		qName,
		consumer,
		false,
		false,
		false,
		false,
		nil,
	)
}
