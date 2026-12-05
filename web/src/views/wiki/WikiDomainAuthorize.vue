<template>
  <main class="domain-page">
    <n-card :title="t('domain.authorize')">
      <n-space vertical size="large">
        <n-alert v-if="!valid || error" type="error" role="status">{{ t(error || "domain.flow_error") }}</n-alert>
        <template v-if="valid">
          <n-text>{{ t("domain.allow_host") }}</n-text>
          <strong class="domain-host">{{ host }}</strong>
          <template v-if="session?.authenticated">
            <n-text depth="3">{{ t("domain.account", { user: session.username || session.display_name || "" }) }}</n-text>
            <template v-if="switchOffer">
              <n-alert type="info">{{ t("domain.switch_prompt") }}</n-alert>
              <n-button type="primary" :loading="busy" @click="switchAndAuthorize">{{ t("domain.switch_confirm") }}</n-button>
            </template>
            <n-button v-else type="primary" :loading="busy" @click="approve">{{ t("domain.confirm") }}</n-button>
            <n-button v-if="error === 'domain.switch_error'" secondary size="small" :loading="busy" @click="refresh">
              {{ t("domain.refresh") }}
            </n-button>
          </template>
          <template v-else-if="session">
            <n-text>{{ t("domain.login_help") }}</n-text>
            <n-space align="center">
              <a href="/login" target="_blank" rel="noopener noreferrer">{{ t("domain.open_login") }}</a>
              <n-button secondary size="small" :loading="busy" @click="refresh">{{ t("domain.refresh") }}</n-button>
            </n-space>
          </template>
          <n-button v-else-if="error" secondary :loading="busy" @click="refresh">{{ t("domain.refresh") }}</n-button>
          <n-spin v-else size="small" />
        </template>
      </n-space>
    </n-card>
  </main>
</template>
<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from "vue";
import { useRoute } from "vue-router";
import { clearCachedSession, fetchSession, type AuthSessionData } from "@/api/auth";
import { setDisplayedTenant } from "@/api/client";
import { domainHost, receiveLink } from "@/api/wiki-domain";
import { useI18n } from "@/i18n";

interface DomainRequest { host: string; challenge: string }
interface TenantOffer extends DomainRequest {
  tenantID: string;
  userID: string;
  sourceTenantID: string;
  csrf: string;
}

const { t } = useI18n();
const route = useRoute();
const host = computed(() => typeof route.query.host === "string" ? route.query.host : "");
const challenge = computed(() => typeof route.query.challenge === "string" ? route.query.challenge : "");
const valid = computed(() => domainHost(host.value) && /^[a-f0-9]{64}$/.test(challenge.value) && Object.keys(route.query).length === 2);
const session = ref<AuthSessionData>();
const offeredTenant = ref<TenantOffer>();
const busy = ref(false);
const error = ref("");
const life = new AbortController();
const switchOffer = computed(() => {
  const offer = offeredTenant.value;
  const current = session.value;
  if (offer && isCurrent(offer) && current?.authenticated && current.csrf_token === offer.csrf
    && current.user_id === offer.userID && current.tenant_id === offer.sourceTenantID) return offer;
});

function isCurrent(request: DomainRequest) {
  return !life.signal.aborted && valid.value && host.value === request.host && challenge.value === request.challenge;
}

function platformPost(path: "/api/v1/wiki-domains/authorize" | "/api/v1/team/switch", body: object, csrf: string) {
  return fetch(path, {
    method: "POST",
    credentials: "same-origin",
    redirect: "error",
    cache: "no-store",
    referrerPolicy: "no-referrer",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
    body: JSON.stringify(body),
    signal: life.signal,
  });
}

async function refresh() {
  if (!valid.value || busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    const current = await fetchSession(true);
    if (!life.signal.aborted) session.value = current;
  } catch {
    if (!life.signal.aborted) error.value = "domain.flow_error";
  } finally {
    busy.value = false;
  }
}

async function requestTicket(request: DomainRequest, auth: AuthSessionData, mayOfferSwitch: boolean) {
  const response = await platformPost(
    "/api/v1/wiki-domains/authorize",
    { host: request.host, challenge: request.challenge },
    auth.csrf_token || "",
  );
  const result = await response.json();
  if (!isCurrent(request)) return;
  if (response.status === 409 && result?.code === "WIKI_TENANT_SELECTION_REQUIRED" && mayOfferSwitch) {
    const tenantID = result.params?.tenant_id;
    if (auth.user_id && auth.tenant_id && auth.csrf_token && typeof tenantID === "string"
      && /^[a-f0-9]{32}$/.test(tenantID) && tenantID !== auth.tenant_id) {
      offeredTenant.value = {
        ...request, tenantID, userID: auth.user_id, sourceTenantID: auth.tenant_id, csrf: auth.csrf_token,
      };
      return;
    }
  }
  if (!response.ok) throw new Error();
  const next = receiveLink(result?.data?.location, request.host);
  if (!next) throw new Error();
  location.assign(next);
}

async function approve() {
  const auth = session.value;
  if (!valid.value || !auth?.authenticated || busy.value) return;
  const request = { host: host.value, challenge: challenge.value };
  busy.value = true;
  error.value = "";
  offeredTenant.value = undefined;
  try {
    await requestTicket(request, auth, true);
  } catch {
    if (isCurrent(request)) error.value = "domain.flow_error";
  } finally {
    busy.value = false;
  }
}

async function switchAndAuthorize() {
  const offer = switchOffer.value;
  if (!offer || busy.value) return;
  busy.value = true;
  error.value = "";
  let failure = "domain.switch_error";
  try {
    const response = await platformPost("/api/v1/team/switch", { tenant_id: offer.tenantID }, offer.csrf);
    if (!response.ok || (await response.json())?.data?.tenant_id !== offer.tenantID) throw new Error();
    if (!isCurrent(offer)) return;

    // The user explicitly changed the scope on this page. Load the rotated
    // session without triggering the implicit scope-change reload.
    clearCachedSession();
    setDisplayedTenant();
    session.value = undefined;
    offeredTenant.value = undefined;
    const fresh = await fetchSession(true);
    if (!isCurrent(offer)) return;
    session.value = fresh;
    if (!fresh.authenticated || fresh.user_id !== offer.userID || fresh.tenant_id !== offer.tenantID || !fresh.csrf_token) {
      throw new Error();
    }
    failure = "domain.flow_error";
    await requestTicket(offer, fresh, false);
  } catch {
    if (isCurrent(offer)) error.value = failure;
  } finally {
    busy.value = false;
  }
}

onMounted(() => {
  void refresh();
  window.addEventListener("focus", refresh);
});
onUnmounted(() => {
  life.abort();
  window.removeEventListener("focus", refresh);
});
</script>
<style scoped>
.domain-page{max-width:32rem;margin:clamp(2rem,10vh,7rem) auto;padding:0 1rem}
.domain-host{overflow-wrap:anywhere}.domain-page a{color:var(--sb-accent)}
</style>
