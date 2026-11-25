<template>
  <ManagedForwardingView v-if="session?.deploy_mode === 'saas'" />
  <ForwardingView v-else />
</template>
<script setup lang="ts">
import { defineAsyncComponent } from "vue";
import { useAuthSession } from "@/api/auth";
const { session } = useAuthSession();
const ManagedForwardingView = defineAsyncComponent(() => import("./ManagedForwardingView.vue"));
const ForwardingView = defineAsyncComponent(() => import("./ForwardingView.vue"));
</script>
