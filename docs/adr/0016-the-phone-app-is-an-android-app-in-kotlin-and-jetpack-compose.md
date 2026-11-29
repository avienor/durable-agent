# The phone app is an Android app in Kotlin and Jetpack Compose, kept in this repository

[ADR-0008](0008-a-personal-companion-its-owner-runs-reached-through-telegram.md) put a phone app off until the core was built and made a Telegram bot the first frontend on the phone. The author now starts an app of its own, because how Iona looks matters to them and a Telegram chat cannot change that. The app targets Android only, since the author has no iOS device to test on. It is written in Kotlin with Jetpack Compose, the UI toolkit Google builds for Android. It lives in `android/` next to the Go core, so a coding agent sees the core and the app in one checkout.

## Considered options

- Expo with React Native gives agents the most TypeScript to learn from and reaches iOS from the same code. Nobody can test Iona on iOS, so that reach buys nothing now.
- Flutter draws its own widgets the same way on every platform. Its support for Material 3 Expressive lags the Android toolkit.
- Compose Multiplatform has the same API as Jetpack Compose and adds iOS and desktop. A Jetpack Compose app can move to it later if iOS ever matters.

## Consequences

- The application ID is `io.github.avienor.iona`. Google Play does not let an app change its ID after the first release.
- The Telegram bot stays. The app is another thin frontend over the same core ([ADR-0001](0001-core-is-a-library.md)).
- How the app reaches the core is still open. The Telegram bot fetches updates itself and needs no public address. The app has to reach the core, and a laptop that sleeps cannot answer it. That question is decided together with where Iona runs.
