// Package queue implements the queue ports with the AWS SDK for Go v2. Pointing
// SQS_ENDPOINT at ElasticMQ or leaving it empty (real SQS) is the only difference.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"payment-processing-platform/internal/application"
)

type SQS struct {
	client *sqs.Client
	url    string
	dlqURL string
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

// Ping checks that the queue answers; it backs the readiness probe.
func (q *SQS) Ping(ctx context.Context) error {
	_, err := q.client.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl:       aws.String(q.url),
		AttributeNames: []types.QueueAttributeName{types.QueueAttributeNameQueueArn},
	})
	return err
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

// UseDLQ resolves the dead-letter queue used by DeadLetter.
func (q *SQS) UseDLQ(ctx context.Context, name string) error {
	out, err := q.client.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String(name)})
	if err != nil {
		return fmt.Errorf("get dlq url %q: %w", name, err)
	}
	q.dlqURL = aws.ToString(out.QueueUrl)
	return nil
}

// MaxReceiveCount is the redrive policy's maxReceiveCount, or 0 when the queue
// has no redrive policy.
func (q *SQS) MaxReceiveCount(ctx context.Context) (int, error) {
	out, err := q.client.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl:       aws.String(q.url),
		AttributeNames: []types.QueueAttributeName{types.QueueAttributeNameRedrivePolicy},
	})
	if err != nil {
		return 0, err
	}
	raw := out.Attributes[string(types.QueueAttributeNameRedrivePolicy)]
	if raw == "" {
		return 0, nil
	}
	var policy struct {
		MaxReceiveCount int `json:"maxReceiveCount"`
	}
	if err := json.Unmarshal([]byte(raw), &policy); err != nil {
		return 0, fmt.Errorf("parse redrive policy %q: %w", raw, err)
	}
	return policy.MaxReceiveCount, nil
}

// ChangeVisibility implements application.WorkQueue.
func (q *SQS) ChangeVisibility(ctx context.Context, m application.Message, d time.Duration) error {
	_, err := q.client.ChangeMessageVisibility(ctx, &sqs.ChangeMessageVisibilityInput{
		QueueUrl: aws.String(q.url), ReceiptHandle: aws.String(m.Handle),
		VisibilityTimeout: int32(math.Ceil(d.Seconds())), // SQS counts whole seconds
	})
	return err
}

// DeadLetter implements application.WorkQueue.
func (q *SQS) DeadLetter(ctx context.Context, m application.Message, reason string) error {
	if q.dlqURL == "" {
		return errors.New("dead-letter queue not configured")
	}
	_, err := q.client.SendMessage(ctx, &sqs.SendMessageInput{
		QueueUrl:    aws.String(q.dlqURL),
		MessageBody: aws.String(string(m.Body)),
		MessageAttributes: map[string]types.MessageAttributeValue{
			"dlq_reason":    {DataType: aws.String("String"), StringValue: aws.String(reason)},
			"receive_count": {DataType: aws.String("Number"), StringValue: aws.String(strconv.Itoa(m.ReceiveCount))},
		},
	})
	return err
}

// Receive long-polls for up to max messages.
func (q *SQS) Receive(ctx context.Context, max int32, waitSeconds int32) ([]application.Message, error) {
	out, err := q.client.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{
		QueueUrl:                    aws.String(q.url),
		MaxNumberOfMessages:         max,
		WaitTimeSeconds:             waitSeconds,
		MessageSystemAttributeNames: []types.MessageSystemAttributeName{types.MessageSystemAttributeNameApproximateReceiveCount},
	})
	if err != nil {
		return nil, err
	}
	msgs := make([]application.Message, 0, len(out.Messages))
	for _, m := range out.Messages {
		count, _ := strconv.Atoi(m.Attributes[string(types.MessageSystemAttributeNameApproximateReceiveCount)])
		msgs = append(msgs, application.Message{Body: []byte(aws.ToString(m.Body)), ReceiveCount: count, Handle: aws.ToString(m.ReceiptHandle)})
	}
	return msgs, nil
}

// Delete implements application.WorkQueue.
func (q *SQS) Delete(ctx context.Context, m application.Message) error {
	_, err := q.client.DeleteMessage(ctx, &sqs.DeleteMessageInput{
		QueueUrl: aws.String(q.url), ReceiptHandle: aws.String(m.Handle),
	})
	return err
}
