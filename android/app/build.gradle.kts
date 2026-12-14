import java.io.File
import java.util.Properties

plugins {
    id("com.android.application")
    // The Flutter Gradle Plugin must be applied after the Android and Kotlin Gradle plugins.
    id("dev.flutter.flutter-gradle-plugin")
}

android {
    namespace = "com.example.litedrop_android"
    compileSdk = flutter.compileSdkVersion
    ndkVersion = flutter.ndkVersion

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    defaultConfig {
        // TODO: Specify your own unique Application ID (https://developer.android.com/studio/build/application-id.html).
        applicationId = "com.example.litedrop_android"
        // You can update the following values to match your application needs.
        // For more information, see: https://flutter.dev/to/review-gradle-config.
        minSdk = flutter.minSdkVersion
        targetSdk = flutter.targetSdkVersion
        // Uses the version code from pubspec.yaml. When using split APKs, 1000 * ABI_VERSION
        // is added automatically by Flutter. (https://developer.android.com/studio/build/configure-apk-splits#configure-APK-versions)
        // You can force using the value of versionCode by specifying the `-P force-version-code-ignoring-abi=true`
        // flag during build.
        versionCode = flutter.versionCode
        versionName = flutter.versionName
    }

    buildTypes {
        release {
            // TODO: Add your own signing config for the release build.
            // Signing with the debug keys for now, so `flutter run --release` works.
            signingConfig = signingConfigs.getByName("debug")
        }
    }
}

kotlin {
    compilerOptions {
        jvmTarget = org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17
    }
}

flutter {
    source = "../.."
}

val goPackage = rootProject.file("../native")
val mobileTools = rootProject.layout.buildDirectory.dir("mobile-tools").get().asFile
val mobileAar = rootProject.layout.buildDirectory.file("litedrop-mobile.aar").get().asFile
val executableSuffix = if (System.getProperty("os.name").startsWith("Windows")) ".exe" else ""
val gomobile = mobileTools.resolve("gomobile$executableSuffix")
val gobind = mobileTools.resolve("gobind$executableSuffix")
val androidSdkProperties = Properties().apply {
    rootProject.file("local.properties").inputStream().use(::load)
}
val androidSdk = androidSdkProperties.getProperty("sdk.dir")
    ?: System.getenv("ANDROID_HOME")
    ?: error("Android SDK location is required to build LiteDrop")

val installMobileTools by tasks.registering(Exec::class) {
    workingDir(goPackage)
    inputs.files(goPackage.resolve("go.mod"), goPackage.resolve("go.sum"))
    outputs.files(gomobile, gobind)
    environment("GOBIN", mobileTools.absolutePath)
    environment("GOTOOLCHAIN", "go1.26.11")
    commandLine("go", "install", "golang.org/x/mobile/cmd/gomobile", "golang.org/x/mobile/cmd/gobind")
}

val buildMobileAar by tasks.registering(Exec::class) {
    dependsOn(installMobileTools)
    workingDir(goPackage)
    inputs.files(fileTree(goPackage) { include("*.go", "go.mod", "go.sum") })
    inputs.property("ndkVersion", flutter.ndkVersion)
    outputs.file(mobileAar)
    environment("PATH", mobileTools.absolutePath + File.pathSeparator + System.getenv("PATH"))
    environment("ANDROID_HOME", androidSdk)
    environment("ANDROID_NDK_HOME", file("$androidSdk/ndk/${flutter.ndkVersion}").absolutePath)
    environment("JAVA_HOME", System.getProperty("java.home"))
    environment("GOTOOLCHAIN", "go1.26.11")
    environment("CGO_CFLAGS", "-O2 -g")
    environment("CGO_CPPFLAGS", "")
    environment("CGO_CXXFLAGS", "-O2 -g")
    environment("CGO_LDFLAGS", "-O2 -g")
    commandLine(
        gomobile.absolutePath, "bind", "-target=android/arm,android/arm64,android/amd64",
        // Pion uses anet to enumerate Android interfaces; anet links net.zoneCache.
        "-ldflags=-checklinkname=0",
        "-androidapi", "24", "-javapkg", "com.example.litedrop_android",
        "-o", mobileAar.absolutePath, ".",
    )
}

dependencies {
    implementation(files(mobileAar).builtBy(buildMobileAar))
    implementation("com.journeyapps:zxing-android-embedded:4.3.0")
}
