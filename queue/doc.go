// Package queue publishes and consumes messages with Vercel Queues.
// By default, the client omits routing headers and Queues pins messages to
// their deployment. Use [RoutingFollow] for pull delivery on a project with
// Track queues enabled.
package queue
