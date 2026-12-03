// Package queue implements the queue ports with the AWS SDK for Go v2. Pointing
// SQS_ENDPOINT at ElasticMQ or leaving it empty (real SQS) is the only difference.
package queue

import (
	"context"
	"fmt"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"payment-processing-platform/internal/application"
)

type SQS struct {
	client *sqs.Client
	url    string
}

// New resolves queueName. Credentials and region come from the standard AWS
// environment variables (AWS_REGION, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY).
// endpoint may be empty to use the real SQS.
func New(ctx context.Context, endpoint, queueName string) (*SQS, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, err
	}
	client := sqs.NewFromConfig(cfg, func(o *sqs.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
	})
	out, err := client.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String(queueName)})
	if err != nil {
		return nil, fmt.Errorf("get queue url %q: %w", queueName, err)
	}
	return &SQS{client: client, url: aws.ToString(out.QueueUrl)}, nil
}

// Publish implements application.EventPublisher.
func (q *SQS) Publish(ctx context.Context, ev application.OutboxEvent) error {
	_, err := q.client.SendMessage(ctx, &sqs.SendMessageInput{
		QueueUrl:    aws.String(q.url),
		MessageBody: aws.String(string(ev.Payload)),
		MessageAttributes: map[string]types.MessageAttributeValue{
			"event_type": {DataType: aws.String("String"), StringValue: aws.String(ev.Type)},
		},
	})
	return err
}

// Received is a message plus the handle needed to delete it.
type Received struct {
	application.Message
	handle string
}

// Receive long-polls for up to max messages.
func (q *SQS) Receive(ctx context.Context, max int32, waitSeconds int32) ([]Received, error) {
	out, err := q.client.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{
		QueueUrl:                    aws.String(q.url),
		MaxNumberOfMessages:         max,
		WaitTimeSeconds:             waitSeconds,
		MessageSystemAttributeNames: []types.MessageSystemAttributeName{types.MessageSystemAttributeNameApproximateReceiveCount},
	})
	if err != nil {
		return nil, err
	}
	msgs := make([]Received, 0, len(out.Messages))
	for _, m := range out.Messages {
		count, _ := strconv.Atoi(m.Attributes[string(types.MessageSystemAttributeNameApproximateReceiveCount)])
		msgs = append(msgs, Received{
			Message: application.Message{Body: []byte(aws.ToString(m.Body)), ReceiveCount: count},
			handle:  aws.ToString(m.ReceiptHandle),
		})
	}
	return msgs, nil
}

func (q *SQS) Delete(ctx context.Context, m Received) error {
	_, err := q.client.DeleteMessage(ctx, &sqs.DeleteMessageInput{
		QueueUrl: aws.String(q.url), ReceiptHandle: aws.String(m.handle),
	})
	return err
}
