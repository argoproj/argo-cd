package commands

import (
	"bytes"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCommandProcessorsCountDefault(t *testing.T) {
	t.Setenv("ARGOCD_NOTIFICATION_CONTROLLER_PROCESSORS_COUNT", "4")

	cmd := NewCommand()

	processorsCount, err := cmd.Flags().GetInt("processors-count")
	require.NoError(t, err)
	assert.Equal(t, 4, processorsCount)
}

func TestNewCommandProcessorsCountInvalidEnvFallsBackToDefault(t *testing.T) {
	t.Setenv("ARGOCD_NOTIFICATION_CONTROLLER_PROCESSORS_COUNT", "0")

	cmd := NewCommand()

	processorsCount, err := cmd.Flags().GetInt("processors-count")
	require.NoError(t, err)
	assert.Equal(t, 1, processorsCount)
}

func TestNewNotificationLogFormatter(t *testing.T) {
	logger := logrus.StandardLogger()
	originalFormatter := logger.Formatter
	originalOutput := logger.Out
	originalLevel := logger.GetLevel()
	t.Cleanup(func() {
		logger.SetFormatter(originalFormatter)
		logger.SetOutput(originalOutput)
		logger.SetLevel(originalLevel)
	})
	logger.SetLevel(logrus.InfoLevel)

	for _, format := range []string{"json", "text"} {
		t.Run(format, func(t *testing.T) {
			var output bytes.Buffer
			logger.SetOutput(&output)
			t.Setenv("FORCE_LOG_COLORS", "0")

			formatter, err := newNotificationLogFormatter(format)
			require.NoError(t, err)
			logger.SetFormatter(formatter)

			logrus.WithField("resource", "argocd/my-app").Info("Trigger 'github-pr' FAILED | revision: | templates: [comment]")
			assert.Empty(t, output.String())

			logrus.Info("Processing completed")
			assert.NotEmpty(t, output.String())
		})
	}
}

func TestNewNotificationTextFormatterForceColors(t *testing.T) {
	logger := logrus.StandardLogger()
	originalFormatter := logger.Formatter
	originalOutput := logger.Out
	originalLevel := logger.GetLevel()
	t.Cleanup(func() {
		logger.SetFormatter(originalFormatter)
		logger.SetOutput(originalOutput)
		logger.SetLevel(originalLevel)
	})
	logger.SetLevel(logrus.InfoLevel)
	t.Setenv("FORCE_LOG_COLORS", "1")

	formatter, err := newNotificationLogFormatter("text")
	require.NoError(t, err)

	var output bytes.Buffer
	logger.SetOutput(&output)
	logger.SetFormatter(formatter)
	logrus.Info("colored")

	assert.Contains(t, output.String(), "\x1b[")
}
