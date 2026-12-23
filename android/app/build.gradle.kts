plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

android {
    namespace = "com.dromos.vpn"
    compileSdk = 34

    defaultConfig {
        applicationId = "com.dromos.vpn"
        minSdk = 26
        targetSdk = 34
        versionCode = 110
        versionName = "1.1.0"
    }

    flavorDimensions += "formfactor"
    productFlavors {
        create("mobile") {
            dimension = "formfactor"
            applicationId = "com.dromos.vpn"
            buildConfigField("String", "FORM_FACTOR", "\"mobile\"")
            ndk {
                abiFilters += listOf("arm64-v8a", "armeabi-v7a")
            }
        }
        create("chromebook") {
            dimension = "formfactor"
            applicationId = "com.dromos.vpn.chromebook"
            buildConfigField("String", "FORM_FACTOR", "\"chromebook\"")
            ndk {
                abiFilters += listOf("x86_64", "arm64-v8a")
            }
        }
    }

    signingConfigs {
        create("release") {
            val ksPath = System.getenv("DROMOS_KEYSTORE_PATH")
            if (!ksPath.isNullOrEmpty() && file(ksPath).exists()) {
                storeFile = file(ksPath)
                storePassword = System.getenv("DROMOS_KEYSTORE_PASS") ?: "dromosvpn"
                keyAlias = System.getenv("DROMOS_KEY_ALIAS") ?: "dromos"
                keyPassword = System.getenv("DROMOS_KEY_PASS") ?: "dromosvpn"
            }
        }
    }

    buildTypes {
        getByName("release") {
            isMinifyEnabled = false
            val ksPath = System.getenv("DROMOS_KEYSTORE_PATH")
            signingConfig = if (!ksPath.isNullOrEmpty() && file(ksPath).exists()) {
                signingConfigs.getByName("release")
            } else {
                signingConfigs.getByName("debug")
            }
        }
    }

    buildFeatures {
        buildConfig = true
    }

    packaging {
        jniLibs {
            useLegacyPackaging = true
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    kotlinOptions {
        jvmTarget = "17"
    }
}

dependencies {
    implementation("androidx.core:core-ktx:1.13.1")
    implementation("androidx.appcompat:appcompat:1.7.0")
}
