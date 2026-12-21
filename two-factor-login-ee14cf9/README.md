# Two-factor sign-in review at ee14cf94

- Head: `ee14cf9491417791243ee1f88bcc411331a9d26e` (carbon-mine/carbonpanel#1031).
- Panel built from that head with `scripts/web-build.sh` and `go build ./cmd/carbon-panel`, bound to 127.0.0.1, Docker pointed at a missing socket, fresh database.
- Browser: Playwright 1.61.0, Chromium 149.0.7827.55 (review harness).
- Viewports: 1440x900 and 390x844, dark and light. Animations settled before each capture.
- New state since the first review: `03b-server-failure`, where the code request is blocked in the browser. The step keeps the code and does not call it wrong.

## Checks (32, 32 passed)

- PASS dark/desktop: code input focused
- PASS dark/desktop: no session stored before code
- PASS dark/desktop: no horizontal overflow
- PASS dark/desktop: server failure is not called a wrong code
- PASS dark/desktop: server failure keeps the code step and code
- PASS dark/desktop: no horizontal overflow with the failure message
- PASS dark/desktop: back returns to password form
- PASS dark/desktop: valid code signs in
- PASS dark/narrow: code input focused
- PASS dark/narrow: no session stored before code
- PASS dark/narrow: no horizontal overflow
- PASS dark/narrow: server failure is not called a wrong code
- PASS dark/narrow: server failure keeps the code step and code
- PASS dark/narrow: no horizontal overflow with the failure message
- PASS dark/narrow: back returns to password form
- PASS dark/narrow: valid code signs in
- PASS light/desktop: code input focused
- PASS light/desktop: no session stored before code
- PASS light/desktop: no horizontal overflow
- PASS light/desktop: server failure is not called a wrong code
- PASS light/desktop: server failure keeps the code step and code
- PASS light/desktop: no horizontal overflow with the failure message
- PASS light/desktop: back returns to password form
- PASS light/desktop: valid code signs in
- PASS light/narrow: code input focused
- PASS light/narrow: no session stored before code
- PASS light/narrow: no horizontal overflow
- PASS light/narrow: server failure is not called a wrong code
- PASS light/narrow: server failure keeps the code step and code
- PASS light/narrow: no horizontal overflow with the failure message
- PASS light/narrow: back returns to password form
- PASS light/narrow: valid code signs in

## Screenshots

- [dark-desktop-01-password.png](dark-desktop-01-password.png)
- [dark-desktop-02-code-step.png](dark-desktop-02-code-step.png)
- [dark-desktop-03-wrong-code.png](dark-desktop-03-wrong-code.png)
- [dark-desktop-03b-server-failure.png](dark-desktop-03b-server-failure.png)
- [dark-desktop-04-recovery-step.png](dark-desktop-04-recovery-step.png)
- [dark-desktop-05-signed-in.png](dark-desktop-05-signed-in.png)
- [dark-narrow-01-password.png](dark-narrow-01-password.png)
- [dark-narrow-02-code-step.png](dark-narrow-02-code-step.png)
- [dark-narrow-03-wrong-code.png](dark-narrow-03-wrong-code.png)
- [dark-narrow-03b-server-failure.png](dark-narrow-03b-server-failure.png)
- [dark-narrow-04-recovery-step.png](dark-narrow-04-recovery-step.png)
- [dark-narrow-05-signed-in.png](dark-narrow-05-signed-in.png)
- [light-desktop-01-password.png](light-desktop-01-password.png)
- [light-desktop-02-code-step.png](light-desktop-02-code-step.png)
- [light-desktop-03-wrong-code.png](light-desktop-03-wrong-code.png)
- [light-desktop-03b-server-failure.png](light-desktop-03b-server-failure.png)
- [light-desktop-04-recovery-step.png](light-desktop-04-recovery-step.png)
- [light-desktop-05-signed-in.png](light-desktop-05-signed-in.png)
- [light-narrow-01-password.png](light-narrow-01-password.png)
- [light-narrow-02-code-step.png](light-narrow-02-code-step.png)
- [light-narrow-03-wrong-code.png](light-narrow-03-wrong-code.png)
- [light-narrow-03b-server-failure.png](light-narrow-03b-server-failure.png)
- [light-narrow-04-recovery-step.png](light-narrow-04-recovery-step.png)
- [light-narrow-05-signed-in.png](light-narrow-05-signed-in.png)
