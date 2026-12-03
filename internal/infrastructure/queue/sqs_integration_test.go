//go:build integration

package queue

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/google/uuid"

	"payment-processing-platform/internal/application"
)

// queues creates a fresh main queue (with a redrive policy to a fresh DLQ) so
// tests do not touch the compose queues.
func queues(t *testing.T, maxReceive int) (main, dlq *SQS) {
	t.Helper()
	endpoint := os.Getenv("SQS_ENDPOINT")
	if endpoint == "" {
		t.Skip("SQS_ENDPOINT not set")
	}
	ctx := context.Background()
	name := "it-" + uuid.NewString()
	// Bootstrap a client; New needs an existing queue, so create the DLQ first.
	boot, err := New(ctx, endpoint, "payments-dlq")
	if err != nil {
		t.Fatal(err)
	}
	c := boot.client
	create := func(n string, attrs map[string]string) string {
		out, err := c.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String(n), Attributes: attrs})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = c.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: out.QueueUrl}) })
		return aws.ToString(out.QueueUrl)
	}
	dlqURL := create(name+"-dlq", nil)
	arn, err := c.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl: aws.String(dlqURL), AttributeNames: []types.QueueAttributeName{types.QueueAttributeNameQueueArn},
	})
	if err != nil {
		t.Fatal(err)
	}
	create(name, map[string]string{
		"VisibilityTimeout": "1",
		"RedrivePolicy":     `{"deadLetterTargetArn":"` + arn.Attributes["QueueArn"] + `","maxReceiveCount":` + strconv.Itoa(maxReceive) + `}`,
	})
	if main, err = New(ctx, endpoint, name); err != nil {
		t.Fatal(err)
	}
	if err := main.UseDLQ(ctx, name+"-dlq"); err != nil {
		t.Fatal(err)
	}
	if dlq, err = New(ctx, endpoint, name+"-dlq"); err != nil {
		t.Fatal(err)
	}
	return main, dlq
}

func receiveOne(t *testing.T, q *SQS, within time.Duration) (application.Message, bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		msgs, err := q.Receive(context.Background(), 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) == 1 {
			return msgs[0], true
		}
	}
	return application.Message{}, false
}

func TestDeadLetterCopiesMessageWithReason(t *testing.T) {
	main, dlq := queues(t, 10)
	ctx := context.Background()
	if err := main.Publish(ctx, application.OutboxEvent{Type: "payment.created", Payload: []byte("not json")}); err != nil {
		t.Fatal(err)
	}
	m, ok := receiveOne(t, main, 5*time.Second)
	if !ok {
		t.Fatal("message not delivered")
	}
	if err := main.DeadLetter(ctx, m, "bad body"); err != nil {
		t.Fatal(err)
	}
	if err := main.Delete(ctx, m); err != nil {
		t.Fatal(err)
	}

	out, err := dlq.client.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{
		QueueUrl: aws.String(dlq.url), WaitTimeSeconds: 2, MessageAttributeNames: []string{"All"},
	})
	if err != nil || len(out.Messages) != 1 {
		t.Fatalf("dlq messages = %d, err = %v", len(out.Messages), err)
	}
	got := out.Messages[0]
	if aws.ToString(got.Body) != "not json" || aws.ToString(got.MessageAttributes["dlq_reason"].StringValue) != "bad body" {
		t.Fatalf("dlq message = %q / %v", aws.ToString(got.Body), got.MessageAttributes)
	}
	if _, ok := receiveOne(t, main, 2*time.Second); ok {
		t.Fatal("message still in the main queue")
	}
}

// Backoff via ChangeVisibility delays the redelivery; a message received more
// than maxReceiveCount times moves to the DLQ on its own (redrive policy).
func TestVisibilityBackoffAndRedrive(t *testing.T) {
	main, dlq := queues(t, 2)
	ctx := context.Background()

	if mrc, err := main.MaxReceiveCount(ctx); err != nil || mrc != 2 {
		t.Fatalf("MaxReceiveCount = %d, %v", mrc, err)
	}
	if err := main.Publish(ctx, application.OutboxEvent{Type: "payment.created", Payload: []byte(`{"payment_id":"x"}`)}); err != nil {
		t.Fatal(err)
	}

	m, ok := receiveOne(t, main, 5*time.Second)
	if !ok || m.ReceiveCount != 1 {
		t.Fatalf("first delivery: ok=%v count=%d", ok, m.ReceiveCount)
	}
	if err := main.ChangeVisibility(ctx, m, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, ok := receiveOne(t, main, 1500*time.Millisecond); ok {
		t.Fatal("redelivered before the backoff elapsed")
	}
	m, ok = receiveOne(t, main, 5*time.Second)
	if !ok || m.ReceiveCount != 2 {
		t.Fatalf("second delivery: ok=%v count=%d", ok, m.ReceiveCount)
	}

	// Not deleted, and the visibility timeout (1s) expires: the third receive
	// exceeds maxReceiveCount, so the queue moves it to the DLQ.
	if _, ok := receiveOne(t, main, 3*time.Second); ok {
		t.Fatal("third delivery from the main queue; want redrive")
	}
	moved, ok := receiveOne(t, dlq, 5*time.Second)
	if !ok || string(moved.Body) != `{"payment_id":"x"}` {
		t.Fatalf("dlq: ok=%v body=%q", ok, moved.Body)
	}
}
