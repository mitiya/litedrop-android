# LiteDrop for Android

[![APK downloads](docs/release-downloads.svg)](https://github.com/mitiya/litedrop-android/releases)

An Android client for transferring files and folders with [LiteDrop for desktop](https://github.com/mitiya/litedrop). Compatible with [LiteDrop 0.6.21](https://github.com/mitiya/litedrop/releases/tag/v0.6.21) on Windows, Linux, and macOS.

## Installation

Download the universal APK from the [latest release](https://github.com/mitiya/litedrop-android/releases/latest). It requires Android 7.0 or later and supports 32-bit ARM, 64-bit ARM, and x86-64.

## Transferring files between Android and a computer

![Scanning a QR code from PowerShell in LiteDrop for Android](docs/litedrop-console-qr.gif)

- To receive a file on your phone, run `litedrop -send photo.jpg` on your computer. In the app, tap **Scan QR code** and point the camera at the code under `short token qr:`. You can also paste the short or long token from the terminal. Tap **Receive file**. Once LiteDrop verifies the SHA-256 checksum, tap **Save as…** and choose where to save the file.
- To send to a computer, open **Send**, choose a file or folder, and tap **Start sharing**. Run `litedrop -recv <code>` on the computer. Keep sharing until the transfer finishes. The long token is available as soon as the session is ready.
- When you scan a code under `web link qr:` or `upload link qr:`, the app asks whether to open it in your browser. If LiteDrop cannot find the short token via Nostr, use the long token. A direct connection over the local network with a long token works without Nostr.

![Receiving a file on Android by pasting a LiteDrop code manually](docs/litedrop-quick-start.gif)

When sending from your phone, the app shows whether the computer requested a reverse TCP connection, whether it connected, and whether it switched to a relay. Tapping **Stop sharing** hides the code immediately and shows the stopping status. To troubleshoot a reverse connection, run `litedrop -recv <code> -mode reverse -debug` on the computer and check the output for port forwarding and address publication via Nostr.

## Building from source

You need Flutter, Android SDK 36 with NDK `28.2.13676358`, and Go available on your `PATH`. Gradle builds the Go AAR from `native` using the pinned `gomobile` version and Go `1.26.11`. The build produces a single APK for `armeabi-v7a`, `arm64-v8a`, and `x86_64`.

```text
flutter pub get
flutter build apk --release
```

The APK is at `build/app/outputs/flutter-apk/app-release.apk`. The project signs it with the Android debug key. Run `flutter analyze` and `flutter test` from the project root, and `go test ./...` from the `native` directory.

## Languages

LiteDrop supports Russian, English, Spanish, German, French, Italian, Portuguese, Simplified Chinese, Japanese, and Korean. It uses your Android language settings and falls back to English if none of your preferred languages are available. On Android 13 and later, you can set LiteDrop's language separately in system settings.

## Documentation

- [Compatibility with LiteDrop 0.6.21](docs/protocol.md) (in Russian)
- [Android client implementation plan](docs/implementation-plan.md) (in Russian)
