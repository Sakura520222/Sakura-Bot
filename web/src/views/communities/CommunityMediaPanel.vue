<template>
  <n-card size="small" :title="t('media.title')" class="media-card">
    <n-space vertical>
      <template v-if="editable||uploadable">
        <input ref="input" type="file" accept="image/jpeg,image/png,image/webp,image/gif,audio/mpeg,audio/wav,audio/ogg,video/mp4,video/webm" hidden @change="select">
        <n-space align="center">
          <n-button :disabled="busy" @click="input?.click()">{{ t("media.choose") }}</n-button>
          <n-text v-if="selected">{{ selected.name }}</n-text>
          <n-button v-if="selected" type="primary" :loading="busy" @click="upload">{{ t("media.upload") }}</n-button>
        </n-space>
      </template>
      <n-alert v-if="error" type="error">{{ error }} <n-button text @click="refresh">{{ t("onboarding.retry") }}</n-button></n-alert>
      <n-empty v-if="!items.length && !loading && !error" :description="t('media.empty')" />
      <div v-for="item in items" :key="item.id" class="media-row">
        <div><a :href="mediaURL(community,item.id)" download>{{ item.name }}</a><small>{{ item.content_type }} · {{ size(item.size_bytes) }}</small></div>
        <n-popconfirm v-if="editable" @positive-click="remove(item.id)">
          <template #trigger><n-button quaternary type="error" size="small" :disabled="busy">{{ t("media.delete") }}</n-button></template>
          {{ t("media.confirm",{name:item.name}) }}
        </n-popconfirm>
      </div>
      <n-button v-if="next" :loading="loading" @click="load(next)">{{ t("media.more") }}</n-button>
    </n-space>
  </n-card>
</template>
<script setup lang="ts">
import { onMounted,onUnmounted,ref } from "vue";
import { isAxiosError } from "axios";
import { useI18n } from "@/i18n";
import { listMedia,mediaURL,newMediaID,removeMedia,uploadMedia,type CommunityAsset } from "@/api/community-media";
const props=defineProps<{community:string;editable:boolean;uploadable?:boolean}>();
const {t}=useI18n();
const items=ref<CommunityAsset[]>([]), next=ref(""), input=ref<HTMLInputElement>(), selected=ref<File>();
const loading=ref(false),busy=ref(false),error=ref("");
const controller=new AbortController();
let uploadID="";
const size=(n:number)=>n<1024*1024 ? Math.ceil(n/1024)+" KiB" : (n/1024/1024).toFixed(1)+" MiB";
function message(err:unknown){return isAxiosError(err)?err.response?.data?.message??t("media.failed"):t("media.failed");}
function select(){
  selected.value=input.value?.files?.[0];
  uploadID=newMediaID();
  error.value="";
  if(selected.value && selected.value.size>8*1024*1024){error.value=t("media.limit");selected.value=undefined;}
}
async function load(after=""){
  loading.value=true;
  try{const page=await listMedia(props.community,after,controller.signal);if(controller.signal.aborted)return;
    items.value=after?[...items.value,...page.items]:page.items; next.value=page.next; error.value="";
  }catch(e){if(!controller.signal.aborted)error.value=message(e);}
  finally{loading.value=false;}
}
function refresh(){void load();}
async function upload(){
  if(!selected.value||busy.value)return;
  busy.value=true;
  try{await uploadMedia(props.community,uploadID,selected.value,controller.signal);
    selected.value=undefined;if(input.value)input.value.value="";await load();
  }catch(e){if(!controller.signal.aborted)error.value=message(e);}
  finally{busy.value=false;}
}
async function remove(id:string){
  if(busy.value)return;busy.value=true;
  try{await removeMedia(props.community,id);await load();}
  catch(e){if(!controller.signal.aborted)error.value=message(e);}
  finally{busy.value=false;}
}
onMounted(refresh);
onUnmounted(()=>controller.abort());
</script>
<style scoped>
.media-card{margin-top:16px}
.media-row{display:flex;align-items:center;justify-content:space-between;gap:8px;padding:6px 0}
.media-row a,.media-row small{display:block;overflow-wrap:anywhere}
.media-row small{color:var(--sb-text-3)}
</style>
