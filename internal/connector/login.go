package connector

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signalcli"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signalid"
)

const (
	FlowRegister = "register"
	FlowLink     = "link"
	FlowExisting = "existing"

	// What the account's phone lists this server as, once linked.
	linkedDeviceName = "Bottled Signal"

	captchaURL = "https://signalcaptchas.org/registration/generate.html"
)

var e164 = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

func (c *Connector) GetLoginFlows() []bridgev2.LoginFlow {
	flows := []bridgev2.LoginFlow{{
		ID:   FlowRegister,
		Name: "Register a phone number",
		Description: "This server becomes the number's primary Signal device. Whatever phone is the primary for it now " +
			"is signed out.",
	}, {
		ID:   FlowLink,
		Name: "Link to your phone",
		Description: "This server becomes a linked device of the Signal account on your phone, like Signal Desktop. " +
			"The phone stays the primary device.",
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if accounts, err := c.RPC.ListAccounts(ctx); err == nil && len(accounts) > 0 {
		flows = append(flows, bridgev2.LoginFlow{
			ID:          FlowExisting,
			Name:        "Use the account already on this server",
			Description: "signal-cli here still has the account for " + accounts[0].Number + ".",
		})
	}
	return flows
}

func (c *Connector) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	switch flowID {
	case FlowRegister:
		return &registerLogin{c: c, user: user}, nil
	case FlowLink:
		return &linkLogin{c: c, user: user}, nil
	case FlowExisting:
		return &existingLogin{c: c, user: user}, nil
	}
	return nil, fmt.Errorf("unknown login flow %q", flowID)
}

// finishLogin makes the bridge's login for an account signal-cli has registered, or is linked to.
func (c *Connector) finishLogin(ctx context.Context, user *bridgev2.User, number string) (*bridgev2.LoginStep, error) {
	accounts, err := c.RPC.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	aci := ""
	for _, a := range accounts {
		if a.Number == number {
			aci = a.ACI
		}
	}
	if !signalid.IsACI(aci) {
		return nil, fmt.Errorf("signal-cli has no account for %s", number)
	}
	primary, err := signalcli.IsPrimary(c.DataDir, number)
	if err != nil {
		return nil, err
	}
	login, err := user.NewLogin(ctx, &database.UserLogin{
		ID:            signalid.LoginID(aci),
		RemoteName:    number,
		RemoteProfile: status.RemoteProfile{Phone: number},
		Metadata:      &UserLoginMetadata{Number: number, Linked: !primary},
	}, &bridgev2.NewLoginParams{DeleteOnConflict: true})
	if err != nil {
		return nil, err
	}
	go login.Client.Connect(login.Log.WithContext(c.br.BackgroundCtx))
	done := "Registered " + number + "."
	if !primary {
		done = "Linked to " + number + "."
	}
	return &bridgev2.LoginStep{
		Type:           bridgev2.LoginStepTypeComplete,
		StepID:         "signal.complete",
		Instructions:   done,
		CompleteParams: &bridgev2.LoginCompleteParams{UserLoginID: login.ID, UserLogin: login},
	}, nil
}

// registerLogin registers a number with signal-cli as its primary device: the number and how to send the code, a
// captcha if Signal wants one, the code, and the PIN if the number has registration lock.
type registerLogin struct {
	c      *Connector
	user   *bridgev2.User
	step   string
	number string
	voice  bool
	code   string
}

var _ bridgev2.LoginProcessUserInput = (*registerLogin)(nil)

const (
	stepNumber  = "signal.number"
	stepCaptcha = "signal.captcha"
	stepCode    = "signal.code"
	stepPIN     = "signal.pin"
)

func (l *registerLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return l.to(stepNumber), nil
}

func (l *registerLogin) Cancel() {}

func (l *registerLogin) to(step string) *bridgev2.LoginStep {
	l.step = step
	s := &bridgev2.LoginStep{Type: bridgev2.LoginStepTypeUserInput, StepID: step, UserInputParams: &bridgev2.LoginUserInputParams{}}
	switch step {
	case stepNumber:
		s.Instructions = "Registering signs out whatever phone is this number's primary Signal device now. You can " +
			"link your phone to this server afterwards, in settings."
		s.UserInputParams.Fields = []bridgev2.LoginInputDataField{
			{Type: bridgev2.LoginInputFieldTypePhoneNumber, ID: "number", Name: "Phone number",
				Description: "In international format, eg +15551234567"},
			{Type: bridgev2.LoginInputFieldTypeSelect, ID: "method", Name: "Send the code by",
				Options: []string{"Text message", "Voice call"}},
		}
	case stepCaptcha:
		s.Instructions = "Signal wants a captcha solved first. Open " + captchaURL + ", solve it, then copy the link " +
			"behind \"Open Signal\" (right-click it) and paste it here."
		s.UserInputParams.Fields = []bridgev2.LoginInputDataField{
			{Type: bridgev2.LoginInputFieldTypeToken, ID: "captcha", Name: "Captcha link", Description: "Starts with signalcaptcha://"},
		}
	case stepCode:
		s.Instructions = "Signal sent a code to " + l.number + "."
		s.UserInputParams.Fields = []bridgev2.LoginInputDataField{
			{Type: bridgev2.LoginInputFieldType2FACode, ID: "code", Name: "Verification code"},
		}
	case stepPIN:
		s.Instructions = l.number + " has registration lock on: enter its Signal PIN."
		s.UserInputParams.Fields = []bridgev2.LoginInputDataField{
			{Type: bridgev2.LoginInputFieldTypePassword, ID: "pin", Name: "Signal PIN"},
		}
	}
	return s
}

func (l *registerLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	l.c.loginMu.Lock()
	defer l.c.loginMu.Unlock()
	switch l.step {
	case stepNumber:
		number := strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(input["number"])
		if !e164.MatchString(number) {
			return nil, errors.New("enter the number with its country code, eg +15551234567")
		}
		l.number, l.voice = number, input["method"] == "Voice call"
		return l.register(ctx, "")
	case stepCaptcha:
		captcha := strings.TrimSpace(input["captcha"])
		if !strings.HasPrefix(captcha, "signalcaptcha://") {
			return nil, errors.New("that isn't a captcha link: it should start with signalcaptcha://")
		}
		return l.register(ctx, captcha)
	case stepCode:
		l.code = strings.NewReplacer("-", "", " ", "").Replace(input["code"])
		return l.verify(ctx, "")
	case stepPIN:
		return l.verify(ctx, strings.TrimSpace(input["pin"]))
	}
	return nil, fmt.Errorf("unexpected login step %s", l.step)
}

func (l *registerLogin) register(ctx context.Context, captcha string) (*bridgev2.LoginStep, error) {
	err := signalcli.Register(ctx, l.c.Binary, l.c.DataDir, l.number, captcha, l.voice)
	if errors.Is(err, signalcli.ErrCaptchaRequired) {
		return l.to(stepCaptcha), nil
	} else if err != nil {
		return nil, err
	}
	return l.to(stepCode), nil
}

func (l *registerLogin) verify(ctx context.Context, pin string) (*bridgev2.LoginStep, error) {
	err := l.c.RPC.Verify(ctx, l.number, l.code, pin)
	if pin == "" && signalcli.IsRegistrationLocked(err) {
		return l.to(stepPIN), nil
	} else if err != nil {
		return nil, err
	}
	return l.c.finishLogin(ctx, l.user, l.number)
}

// linkLogin links signal-cli to the account on the user's phone as a new device: the phone scans a QR code, and then
// signal-cli gets the account's keys from it.
type linkLogin struct {
	c    *Connector
	user *bridgev2.User
	uri  string
}

var _ bridgev2.LoginProcessDisplayAndWait = (*linkLogin)(nil)

func (l *linkLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return l.newLink(ctx)
}

// newLink shows a new link's QR code. Each lasts two minutes; signal-cli forgets an older one when it times out.
func (l *linkLogin) newLink(ctx context.Context) (*bridgev2.LoginStep, error) {
	uri, err := l.c.RPC.StartLink(ctx)
	if err != nil {
		return nil, err
	}
	l.uri = uri
	return &bridgev2.LoginStep{
		Type:   bridgev2.LoginStepTypeDisplayAndWait,
		StepID: "signal.link",
		Instructions: "On your phone, open Signal › Settings › Linked devices › Link new device, and scan this " +
			"code. Your phone stays the primary device. If your phone offers to transfer your message history, " +
			"accept: it's brought in here once your phone has sent it. This server also gets your contacts and " +
			"groups, and messages from now on.",
		DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{Type: bridgev2.LoginDisplayTypeQR, Data: uri},
	}, nil
}

func (l *linkLogin) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	account, err := l.c.RPC.FinishLink(ctx, l.uri, linkedDeviceName)
	if errors.Is(err, signalcli.ErrLinkTimedOut) {
		return l.newLink(ctx)
	} else if err != nil {
		return nil, err
	}
	l.c.loginMu.Lock()
	defer l.c.loginMu.Unlock()
	step, err := l.c.finishLogin(ctx, l.user, account.Number)
	if err == nil && account.EphemeralBackupKey != nil && l.c.OnHistoryKey != nil {
		l.c.OnHistoryKey(account.Number, account.EphemeralBackupKey)
	}
	return step, err
}

// Cancel can't stop signal-cli waiting for the scan; it gives up by itself after two minutes.
func (l *linkLogin) Cancel() {}

// existingLogin takes over an account signal-cli already has, eg after logging out here, or from before the bridge
// kept its own login.
type existingLogin struct {
	c    *Connector
	user *bridgev2.User
}

var _ bridgev2.LoginProcessUserInput = (*existingLogin)(nil)

func (l *existingLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	accounts, err := l.c.RPC.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	switch len(accounts) {
	case 0:
		return nil, errors.New("signal-cli has no account here")
	case 1:
		return l.c.finishLogin(ctx, l.user, accounts[0].Number)
	}
	numbers := make([]string, len(accounts))
	for i, a := range accounts {
		numbers[i] = a.Number
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       "signal.existing",
		Instructions: "signal-cli has several accounts here.",
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{
			{Type: bridgev2.LoginInputFieldTypeSelect, ID: "number", Name: "Account", Options: numbers},
		}},
	}, nil
}

func (l *existingLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	return l.c.finishLogin(ctx, l.user, input["number"])
}

func (l *existingLogin) Cancel() {}
