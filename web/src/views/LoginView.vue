<template>
  <div class="login-container">
    <main class="login-card">
      <header class="login-heading">
        <div class="login-brand"><span class="login-logo" aria-hidden="true">🌸</span><span>Sakura-Bot</span></div>
        <h1 class="login-title">{{ linkMode ? t("auth.telegram.link") : registering && activeTab === "password" ? registerLabel : "登录控制台" }}</h1>
        <n-alert v-if="sessionChecked && !isHTTPS" type="warning" :bordered="false" class="http-banner">
          当前通过非 HTTPS 访问，已启用自部署 HTTP 兼容模式；公网环境请配置 HTTPS 反代。
        </n-alert>
      </header>

      <div class="login-content">
        <n-alert
          v-if="errorMessage"
          type="error"
          class="login-alert"
          closable
          @close="errorMessage = ''"
        >
          {{ errorMessage }}
        </n-alert>

        <section v-if="linkMode" class="login-form">
          <p>{{ t("auth.telegram.link_hint") }}</p>
          <n-form-item :label="t('auth.telegram.password')">
            <n-input v-model:value="linkPassword" type="password" size="large" show-password-on="click"
              :input-props="{ autocomplete: 'current-password' }" @keyup.enter="handleTelegram(true)" />
          </n-form-item>
          <n-button block type="primary" size="large" :loading="loading" @click="handleTelegram(true)">
            {{ t("auth.telegram.link") }}
          </n-button>
          <n-button block quaternary @click="router.push('/')">{{ t("auth.telegram.back") }}</n-button>
        </section>
        <n-tabs v-else v-model:value="activeTab" type="segment" animated>
          <n-tab-pane v-if="telegramReady" name="telegram" tab="Telegram">
            <div class="login-form mt-sm">
              <p v-if="publicRegistration" class="login-hint">{{ t("auth.registration.telegram_hint") }}</p>
              <n-form-item :label="inviteLabel">
                <n-input v-model:value="inviteCode" :maxlength="64" :placeholder="publicRegistration ? undefined : t('auth.telegram.invite_hint')" size="large" @keyup.enter="handleTelegram(false)" />
              </n-form-item>
              <n-button block type="primary" size="large" :loading="loading" @click="handleTelegram(false)">
                {{ t("auth.telegram.sign_in") }}
              </n-button>
            </div>
          </n-tab-pane>
          <!-- Tab 1: 本地管理员密码 / 首次初始化 -->
          <n-tab-pane v-if="localAuthReady" name="password" :tab="needsLocalSetup ? '首次设置管理员' : '账号密码'">
            <n-form
              v-if="needsLocalSetup && localSetupAvailable"
              ref="setupFormRef"
              :model="setupForm"
              :rules="setupRules"
              :show-require-mark="false"
              class="login-form mt-sm"
            >
              <n-alert type="info" :bordered="false" class="login-alert">
                {{ t("auth.setup.instruction") }}
              </n-alert>
              <n-form-item label="管理员用户名" path="username">
                <n-input v-model:value="setupForm.username" placeholder="如 admin（3-32 位字母/数字/_/-）" size="large" />
              </n-form-item>
              <n-form-item label="管理员密码" path="password">
                <n-input
                  v-model:value="setupForm.password"
                  type="password"
                  show-password-on="click"
                  placeholder="至少 8 位强密码"
                  size="large"
                />
              </n-form-item>
              <n-form-item :label="t('auth.setup.token')" path="setupToken">
                <n-input
                  v-model:value="setupForm.setupToken"
                  type="password"
                  size="large"
                  :input-props="{ autocomplete: 'off' }"
                  @keyup.enter="handleSetup"
                />
              </n-form-item>
              <n-button type="primary" block size="large" :loading="loading" @click="handleSetup">
                创建管理员并登录
              </n-button>
            </n-form>
            <n-alert v-else-if="needsLocalSetup" type="info" :bordered="false" class="login-alert">
              {{ t("auth.setup.server_only") }}
            </n-alert>

            <n-form
              v-else
              ref="pwdFormRef"
              :model="pwdForm"
              :rules="pwdRules"
              :show-require-mark="false"
              class="login-form mt-sm"
            >
              <n-form-item label="用户名" path="username">
                <n-input v-model:value="pwdForm.username" placeholder="请输入用户名" size="large" />
              </n-form-item>
              <n-form-item label="密码" path="password">
                <n-input
                  v-model:value="pwdForm.password"
                  type="password"
                  show-password-on="click"
                  placeholder="请输入密码"
                  size="large"
                  :input-props="{ autocomplete: registering ? 'new-password' : 'current-password' }"
                  @keyup.enter="handlePasswordLogin"
                />
              </n-form-item>
              <n-form-item v-if="registering" :label="inviteLabel">
                <n-input v-model:value="inviteCode" :maxlength="64" size="large" @keyup.enter="handlePasswordLogin" />
              </n-form-item>
              <n-button type="primary" block size="large" :loading="loading" @click="handlePasswordLogin">
                {{ registering ? registerLabel : "登录" }}
              </n-button>
              <n-button quaternary block @click="registering = !registering">
                {{ registering ? t("auth.telegram.existing") : registerLabel }}
              </n-button>
            </n-form>
          </n-tab-pane>

          <!-- Tab 2: 过渡期管理 Token 登录（同样签发 HttpOnly 会话 Cookie） -->
          <n-tab-pane v-if="legacyTokenAvailable" name="token" tab="管理 Token">
            <n-form
              ref="formRef"
              :model="formData"
              :rules="rules"
              :show-require-mark="false"
              class="login-form mt-sm"
            >
              <n-form-item label="管理 Token" path="token">
                <n-input
                  ref="tokenInputRef"
                  v-model:value="formData.token"
                  type="password"
                  show-password-on="click"
                  placeholder="请输入管理 Token"
                  size="large"
                  :input-props="{ autocomplete: 'current-password' }"
                  @keyup.enter="handleTokenLogin"
                />
              </n-form-item>
              <n-button type="primary" block size="large" :loading="loading" @click="handleTokenLogin">
                登录
              </n-button>
            </n-form>
            <p class="login-hint">管理 Token 为主 Bot Token 的 SHA256 前 16 位（迁移期兼容，登录后使用 HttpOnly 会话 Cookie）。</p>
          </n-tab-pane>
        </n-tabs>

        <template v-if="devModeAvailable && !linkMode">
          <n-divider class="login-divider">或者</n-divider>
          <n-button block secondary size="large" :loading="devLoading" @click="handleDevLogin">
            开发模式
          </n-button>
        </template>
      </div>
    </main>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, reactive, watch, onMounted } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMessage, type FormInst, type FormRules, type InputInst } from "naive-ui";
import { fetchSession, loginV1, refreshSessionV1, setupLocalAdmin, startTelegramAuth, registerWithInviteV1 } from "@/api/auth";

import { useI18n } from "@/i18n";

const { t } = useI18n();
const router = useRouter();
const route = useRoute();
const message = useMessage();

async function afterLogin() {
  const s = await fetchSession();
  const proposal = route.query.wiki_proposal;
  return router.push(
    (s.legacy_admin_access !== false || s.original_wiki_admin_access===true) && typeof proposal === "string" && /^[a-f0-9]{32}$/.test(proposal)
      ? { name: "WikiAdmin", query: { proposal } }
      : s.legacy_admin_access === false ? "/communities" : "/",
  );
}

const loading = ref(false);
const devLoading = ref(false);
const sessionChecked = ref(false);
const isHTTPS = ref(true);
const devModeAvailable = ref(false);
const legacyTokenAvailable = ref(false);
const localAuthReady = ref(false);
const needsLocalSetup = ref(false);
const localSetupAvailable = ref(false);
const activeTab = ref<"password" | "token" | "telegram">("token");
const telegramReady = ref(false);
const linkMode = ref(false);
const linkPassword = ref("");
const inviteCode = ref("");
const registering = ref(false);
const publicRegistration = ref(false);
const inviteLabel = computed(() => t(publicRegistration.value ? "auth.registration.optional_invite" : "auth.telegram.invite"));
const registerLabel = computed(() => t(publicRegistration.value ? "auth.registration.create" : "auth.telegram.register"));
const errorMessage = ref("");

const formRef = ref<FormInst | null>(null);
const pwdFormRef = ref<FormInst | null>(null);
const setupFormRef = ref<FormInst | null>(null);
const tokenInputRef = ref<InputInst | null>(null);

const formData = reactive({ token: "" });
const pwdForm = reactive({ username: "", password: "" });
const setupForm = reactive({ username: "admin", password: "", setupToken: "" });

const rules: FormRules = {
  token: [{ required: true, message: "请输入管理 Token", trigger: ["input", "blur"] }],
};
const pwdRules: FormRules = {
  username: [{ required: true, message: "请输入用户名", trigger: ["input", "blur"] }],
  password: [{ required: true, message: "请输入密码", trigger: ["input", "blur"] }],
};
const setupRules: FormRules = {
  username: [{ required: true, message: "请输入管理员用户名", trigger: ["input", "blur"] }],
  setupToken: [{ required: true, message: t("auth.setup.token_required"), trigger: ["input", "blur"] }],
  password: [
    { required: true, message: "请输入管理员密码", trigger: ["input", "blur"] },
    { min: 8, message: "密码长度至少 8 位", trigger: ["input", "blur"] },
  ],
};

watch([() => formData.token, () => pwdForm.username, () => pwdForm.password, () => setupForm.password, () => setupForm.setupToken], () => {
  errorMessage.value = "";
});

function extractApiError(err: unknown, fallback: string): string {
  const resp = (err as { response?: { data?: { message?: string; detail?: string } } })?.response?.data;
  return resp?.message || resp?.detail || fallback;
}

async function handleSetup() {
  if (loading.value) return;
  errorMessage.value = "";
  try {
    await setupFormRef.value?.validate();
  } catch {
    return;
  }
  loading.value = true;
  try {
    await setupLocalAdmin({
      username: setupForm.username.trim(),
      display_name: setupForm.username.trim(),
      password: setupForm.password,
      setup_token: setupForm.setupToken.trim(),
    });
    await fetchSession(true);
    message.success("管理员初始化成功，已登录");
    void afterLogin();
  } catch (err) {
    const text = extractApiError(err, "初始化管理员失败");
    errorMessage.value = text;
    message.error(text);
  } finally {
    loading.value = false;
  }
}

async function handlePasswordLogin() {
  if (loading.value) return;
  errorMessage.value = "";
  try {
    await pwdFormRef.value?.validate();
  } catch {
    return;
  }
  loading.value = true;
  try {
    const credentials = { username: pwdForm.username.trim(), password: pwdForm.password };
    if (registering.value) {
      await registerWithInviteV1({ ...credentials, invite_code: inviteCode.value.trim() });
    } else {
      await loginV1(credentials);
    }
    await fetchSession(true);
    message.success("登录成功");
    void afterLogin();
  } catch (err) {
    const text = extractApiError(err, "用户名或密码错误");
    errorMessage.value = text;
    message.error(text);
  } finally {
    loading.value = false;
  }
}

async function handleTokenLogin() {
  if (loading.value) return;
  errorMessage.value = "";
  try {
    await formRef.value?.validate();
  } catch {
    return;
  }
  loading.value = true;
  try {
    await loginV1({ token: formData.token.trim() });
    await fetchSession(true);
    message.success("登录成功");
    void afterLogin();
  } catch (err) {
    const text = extractApiError(err, "登录失败，请检查 Token 是否正确");
    errorMessage.value = text;
    message.error(text);
  } finally {
    loading.value = false;
  }
}

async function handleDevLogin() {
  if (devLoading.value) return;
  errorMessage.value = "";
  devLoading.value = true;
  try {
    await loginV1({ token: "dev" });
    await fetchSession(true);
    message.info("已进入开发模式");
    void afterLogin();
  } catch (err) {
    const text = extractApiError(err, "开发模式登录失败");
    errorMessage.value = text;
    message.error(text);
  } finally {
    devLoading.value = false;
  }
}

async function handleTelegram(link: boolean) {
  if (loading.value) return;
  errorMessage.value = "";
  loading.value = true;
  try {
    const proposal = route.query.wiki_proposal;
    await startTelegramAuth(link, link ? linkPassword.value : inviteCode.value,
      typeof proposal === "string" && /^[a-f0-9]{32}$/.test(proposal) ? proposal : undefined);
  } catch (err) {
    errorMessage.value = extractApiError(err, t("auth.telegram.failed"));
    loading.value = false;
  }
}

onMounted(async () => {
  try {
    let s = await fetchSession(true, { startup: true });
    sessionChecked.value = true;
    isHTTPS.value = s.https;
    telegramReady.value = !!s.telegram_oidc_ready;
    publicRegistration.value = !!s.public_registration;
    if (route.query.telegram_linked === "1" && s.authenticated) {
      message.success(t("auth.telegram.linked"));
    }
    const reason = route.query.telegram_error;
    if (typeof reason === "string" && ["invite", "conflict", "expired", "cancelled", "unavailable", "failed", "limited"].includes(reason)) {
      errorMessage.value = t("auth.telegram.error_" + reason);
    }
    if (s.authenticated && s.telegram_link_available && route.query.link_telegram === "1") {
      linkMode.value = true;
      return;
    }
    devModeAvailable.value = !!s.dev_mode;
    legacyTokenAvailable.value = s.legacy_token_auth;
    localAuthReady.value = !!s.local_auth_ready;
    needsLocalSetup.value = !!s.needs_local_setup;
    localSetupAvailable.value = !!s.local_setup_available;
    if (s.authenticated) {
      void afterLogin();
      return;
    }
    // 访问令牌刚过期但刷新令牌仍有效（例如隔天重新打开控制台）：静默续期后直接进入，无需重新输入密码。
    // 续期失败说明刷新令牌也已失效，正常停留在登录页。
    if (s.local_auth_ready && s.can_refresh !== false) {
      try {
        await refreshSessionV1();
        s = await fetchSession(true);
        if (s.authenticated) {
          void afterLogin();
          return;
        }
      } catch {
        // 续期失败：保留上方已读取的会话状态，展示登录表单。
      }
    }
    if (telegramReady.value && !s.needs_local_setup) {
      activeTab.value = "telegram";
    } else if (s.local_auth_ready && !s.needs_local_setup) {
      activeTab.value = "password";
    } else {
      activeTab.value = s.legacy_token_auth ? "token" : "password";
    }
  } catch {
    devModeAvailable.value = !!import.meta.env.DEV;
  }
  tokenInputRef.value?.focus();
});
</script>

<style scoped>
.login-container {
  display: grid;
  place-items: center;
  min-height: 100vh;
  min-height: 100dvh;
  padding: 32px;
  background: var(--sb-bg);
}

.login-card {
  display: grid;
  grid-template-columns: minmax(0, .9fr) minmax(0, 1.1fr);
  align-items: center;
  gap: clamp(24px, 5vw, 64px);
  width: min(100%, 820px);
  padding: clamp(24px, 5vw, 48px);
  background: var(--sb-surface);
  border: 1px solid var(--sb-border);
  border-radius: var(--sb-radius-xl);
  box-shadow: var(--sb-shadow-1);
}

.login-brand {
  display: flex;
  align-items: center;
  gap: 10px;
  color: var(--sb-text);
  font-size: 16px;
  font-weight: 650;
}

.login-logo {
  display: grid;
  place-items: center;
  width: 42px;
  height: 42px;
  flex: none;
  border-radius: var(--sb-radius);
  background: var(--sb-accent-container);
  font-size: 23px;
}

.login-title {
  margin: 18px 0 0;
  color: var(--sb-text);
  font-size: clamp(26px, 3.5vw, 36px);
  font-weight: 650;
  line-height: 1.3;
  letter-spacing: -.025em;
}

.login-subtitle {
  margin: 8px 0 0;
  color: var(--sb-text-2);
  font-size: 14px;
  line-height: 1.5;
}

.http-banner {
  margin-top: 16px;
  font-size: 12px;
}

.login-content {
  min-width: 0;
}

.login-alert {
  margin-bottom: 14px;
}

.login-divider {
  margin: 20px 0 14px;
}

.login-hint {
  margin: 14px 0 0;
  color: var(--sb-text-3);
  font-size: 12px;
  line-height: 1.6;
}

@media (max-width: 640px) {
  .login-container {
    padding: 16px;
  }

  .login-card {
    grid-template-columns: minmax(0, 1fr);
    max-width: 420px;
    gap: 24px;
    padding: 24px 20px;
  }

  .login-title {
    margin-top: 14px;
  }
}
</style>
